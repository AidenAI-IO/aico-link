"""MobileGym v1 client. Each Bridge slot owns one browser lease."""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Callable
from contextlib import AsyncExitStack, asynccontextmanager
from typing import Any
from urllib.parse import urlsplit
from uuid import uuid4

import httpx

from .actions import action_to_dict

logger = logging.getLogger(__name__)
LEASE_SECONDS = 600
POOL_RETRY_SECONDS = 60
# The service allows 90s for page admission, 75s for browser work and up to
# 15s for cleanup. Keep the normal read deadline for input and screenshots.
LOAD_TIMEOUT = httpx.Timeout(185, connect=5)


class PhoneError(RuntimeError):
    def __init__(self, operation: str, status: int, retry_after: str = ""):
        self.status = status
        self.retry_after = retry_after
        super().__init__(f"MobileGym {operation} returned HTTP {status}")


def _retry_delay(exc: Exception, deadline: float) -> int | None:
    # Only failed connections and explicit admission refusals are safe to
    # retry. A read timeout may already have created a session.
    if isinstance(exc, (httpx.ConnectError, httpx.ConnectTimeout)):
        delay = 3
    elif isinstance(exc, PhoneError) and (exc.status == 429 or (exc.status == 503 and exc.retry_after)):
        delay = max(1, int(exc.retry_after)) if exc.retry_after.isdecimal() else 1
    else:
        return None
    if time.monotonic() + delay > deadline:
        return None
    logger.info("MobileGym unavailable, retrying allocation in %ds", delay)
    return delay


class RemotePhone:
    def __init__(self, client: httpx.AsyncClient, key: str, *, retry_seconds: int = POOL_RETRY_SECONDS):
        self.retry_seconds = retry_seconds
        self.on_replaced: Callable[[], None] | None = None
        self._replacement: asyncio.Task[None] | None = None
        self._needs_capture = False
        self.commit = ""
        self.jpeg_quality = False
        self.stability_grid_v1 = False
        self._client = client
        self._key = key
        self._path = ""
        self._token = ""
        self._renew_at = 0.0
        self._request_lock = asyncio.Lock()
        self._grid_busy_until = 0.0

    async def _send(self, method: str, endpoint: str, body=None) -> httpx.Response:
        create = method == "POST" and not endpoint
        if not create and not self._path:
            raise PhoneError(endpoint or method, 404)
        path = "v1/sessions" if create else self._path + endpoint
        token = self._key if create else self._token
        started = time.monotonic()
        try:
            response = await self._client.request(
                method, path, json=body, headers={"Authorization": f"Bearer {token}"},
                timeout=LOAD_TIMEOUT if create or endpoint == "/reset" else self._client.timeout,
            )
        except httpx.TimeoutException as exc:
            if create and isinstance(exc, httpx.ConnectTimeout):
                raise
            raise TimeoutError(f"MobileGym {endpoint or method} timed out") from exc
        logger.debug(
            "MobileGym %s %s client_ms=%.2f server_timing=%s",
            method, endpoint, (time.monotonic() - started) * 1000, response.headers.get("Server-Timing"),
        )
        if response.status_code == 504:
            raise TimeoutError(f"MobileGym {endpoint or method} returned HTTP 504")
        if not response.is_success:
            raise PhoneError(endpoint or method, response.status_code, response.headers.get("Retry-After", ""))
        if method == "GET" and endpoint.partition("?")[0] == "/screenshot" and response.content:
            self._needs_capture = False
        return response

    async def allocate(self) -> None:
        started = time.monotonic()
        lease = (await self._send("POST", "", {"ttl_sec": LEASE_SECONDS})).json()
        self._path = "v1/sessions/" + lease["id"]
        self._token = lease["token"]
        self._renew_at = started + LEASE_SECONDS / 2

    async def close(self) -> None:
        async with self._request_lock:
            if self._replacement is not None:
                self._replacement.cancel()
                await asyncio.gather(self._replacement, return_exceptions=True)
                self._replacement = None
            await self._release()

    async def _release(self) -> None:
        if not self._path:
            return
        try:
            await self._send("DELETE", "")
        except PhoneError as exc:
            if exc.status != 404:
                raise
        finally:
            self._path = self._token = ""

    async def _replace(self) -> None:
        deadline = time.monotonic() + self.retry_seconds
        while True:
            try:
                await self.allocate()
                break
            except (PhoneError, httpx.ConnectError, httpx.ConnectTimeout) as exc:
                delay = _retry_delay(exc, deadline)
                if delay is None:
                    raise
                await asyncio.sleep(delay)
        try:
            if self.commit:
                self.commit, self.jpeg_quality, self.stability_grid_v1 = await _service_info(self._client)
            if self.on_replaced is not None:
                # A heartbeat can finish the replacement before the next command.
                # Keep the write barrier until a new screen was actually captured.
                self._needs_capture = True
                self.on_replaced()
                logger.warning("MobileGym phone replaced. The new phone is on the home screen.")
        except BaseException:
            await self._release()
            raise

    async def _join_replacement(self) -> None:
        # A short Launcher command deadline can expire during a drain. Let
        # allocation finish independently, but never replay a canceled command.
        if self._replacement is not None:
            try:
                await asyncio.shield(self._replacement)
            finally:
                if self._replacement.done():
                    self._replacement = None

    async def _renew_if_due(self) -> None:
        started = time.monotonic()
        if started >= self._renew_at:
            await self._send("POST", "/renew", {"ttl_sec": LEASE_SECONDS})
            self._renew_at = started + LEASE_SECONDS / 2

    async def keep_alive(self) -> None:
        """Keep idle phones leased. Only Launcher may replace a phone between requests."""
        while True:
            await asyncio.sleep(LEASE_SECONDS / 3)
            try:
                async with self._request_lock:
                    await self._join_replacement()
                    try:
                        await self._renew_if_due()
                    except PhoneError as exc:
                        if exc.status != 404 or self.on_replaced is None:
                            raise
                        await self._replace()
            except (httpx.HTTPError, RuntimeError, TimeoutError, ValueError) as exc:
                logger.warning("Could not renew idle phone lease: %s", exc)

    async def _after_launcher_replacement(self, method: str, endpoint: str, body) -> httpx.Response:
        await self._join_replacement()
        # Coordinates and intent belong to the previous phone's screen.
        if method != "GET":
            raise RuntimeError("MobileGym phone was replaced. Capture the screen again before retrying.")
        return await self._send(method, endpoint, body)

    async def _request(self, method: str, endpoint: str, body=None) -> httpx.Response:
        original_path = self._path
        async with self._request_lock:
            # A request may be queued behind a heartbeat or a replacement
            # that outlived a canceled Launcher command.
            if (self._replacement is not None or original_path != self._path
                    or (self._needs_capture and method != "GET")):
                return await self._after_launcher_replacement(method, endpoint, body)
            try:
                # Cancelling an HTTP read does not stop a server-side capture.
                # Only the next screenshot may retry a busy rejection.
                screenshot = method == "GET" and endpoint.partition("?")[0] == "/screenshot"
                until = self._grid_busy_until if screenshot else 0.0
                self._grid_busy_until = 0.0
                while True:
                    try:
                        await self._renew_if_due()
                        return await self._send(method, endpoint, body)
                    except PhoneError as exc:
                        if exc.status != 409 or time.monotonic() >= until:
                            raise
                        await asyncio.sleep(0.05)
            except PhoneError as exc:
                if exc.status != 404:
                    raise
                if self.on_replaced is not None:
                    self._replacement = asyncio.create_task(self._replace())
                    return await self._after_launcher_replacement(method, endpoint, body)
                # Benchmark tasks may switch phones only at reset.
                if endpoint != "/reset":
                    raise
                await self._replace()
                return await self._send(method, endpoint, body)

    async def reset(self, app_ids: list[str] | None = None) -> None:
        await self._request("POST", "/reset", {"app_ids": app_ids or []})

    async def apply_initial_state(self, initial_state: dict[str, Any]) -> None:
        await self._request("PATCH", "/state", initial_state)

    async def send_input(self, operation: str, **params: Any) -> None:
        try:
            await self._request("POST", "/input", {"type": operation, **params})
        except PhoneError as exc:
            # An expired phone has no outstanding contact to cancel.
            if operation != "cancel" or exc.status != 404:
                raise

    async def os_operation(self, operation: dict[str, Any]) -> dict[str, Any]:
        body = dict(operation)
        body.pop("scheme", None)  # The phone derives the URL scheme itself.
        scheduled = body.pop("schedule_ts", None)
        if scheduled is not None:
            now = (await self._request("POST", "/os", {"type": "clock"})).json()
            if now is not None and scheduled > now:
                # AicoAppSession records future requests without delivering them early.
                return {"data": {"notification_id": uuid4().hex}, "scheduled": True}
        return (await self._request("POST", "/os", body)).json()

    async def read_clipboard(self) -> str:
        return (await self._request("GET", "/clipboard")).json()["text"]

    async def write_clipboard(self, text: str) -> None:
        await self._request("PUT", "/clipboard", {"text": text})

    async def foreground_app(self, app_id: str) -> None:
        await self._request("POST", "/actions?capture=false", {"type": "AWAKE", "value": app_id})
        if (await self.get_route()).get("app") != app_id:
            raise RuntimeError(f"MobileGym failed to open {app_id}")

    async def get_state(self):
        return (await self._request("GET", "/state")).json()

    async def get_route(self):
        return (await self._request("GET", "/route")).json()

    async def capture_frame(self, requested_format: str, quality: int) -> bytes:
        # Older v1 servers always encode JPEG at 80. Use lossless input for
        # local conversion when a different quality was requested.
        if requested_format.strip().lower() in {"jpg", "jpeg"} and (quality == 80 or self.jpeg_quality):
            return (await self._request("GET", f"/screenshot?format=jpeg&quality={quality}")).content
        return await self.capture_png()

    async def capture_png(self) -> bytes:
        return (await self._request("GET", "/screenshot?format=png")).content

    async def capture_stability_grid(self, deadline: float) -> bytes | None:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            return None
        # Bound lock contention, renewal and HTTP I/O together. wait_for
        # waits for cancellation to unwind before the next operation runs.
        try:
            return await asyncio.wait_for(self._sample_grid(deadline), remaining)
        except (asyncio.TimeoutError, TimeoutError):
            return None

    async def _sample_grid(self, deadline: float) -> bytes | None:
        # A motion sample cannot satisfy the Launcher's fresh screenshot
        # requirement or initiate a replacement during an input sequence.
        async with self._request_lock:
            if self._replacement is not None or self._needs_capture or time.monotonic() >= deadline:
                return None
            try:
                await self._renew_if_due()
                remaining = int((deadline - time.monotonic()) * 1000)
                if remaining < 1:
                    return None
                response = await self._send("GET", f"/stability-grid?timeout_ms={remaining}")
            except (asyncio.CancelledError, TimeoutError):
                self._grid_busy_until = time.monotonic() + 1
                raise
            self._grid_busy_until = 0.0
            if response.status_code == 204 or time.monotonic() >= deadline:
                return None
            if len(response.content) != 40 * 80 * 8:
                raise ValueError("Invalid MobileGym stability grid size")
            return response.content

    async def scroll_top(self) -> float | None:
        return (await self._request("GET", "/scroll")).json()["scroll_top"]

    async def get_observation(self):
        return {"screenshot_bytes": (await self._request("GET", "/screenshot")).content}

    async def step(self, action: Any, *, capture: bool = True):
        payload = action_to_dict(action)
        if payload["action_type"] == "WAIT":
            await asyncio.sleep(payload["data"]["value"])
            return {"observation": await self.get_observation()} if capture else None
        body = {"type": payload["action_type"], **payload["data"]}
        endpoint = "/actions" if capture else "/actions?capture=false"
        frame = await self._request("POST", endpoint, body)
        return {"observation": {"screenshot_bytes": frame.content}} if capture else None


def validate_service(url: str, key: str) -> None:
    if not url:
        raise ValueError("Set MOBILEGYM_PHONE_API_URL to the MobileGym API root")
    parsed = urlsplit(url)
    if (parsed.scheme not in {"http", "https"} or not parsed.hostname
            or parsed.username is not None or parsed.query or parsed.fragment):
        raise ValueError("Provide an HTTP(S) MobileGym API URL without credentials, query or fragment")
    if not key or not key.isascii() or any(c.isspace() for c in key):
        raise ValueError("Set MOBILEGYM_API_KEY to the service key")


async def _service_info(client: httpx.AsyncClient) -> tuple[str, bool, bool]:
    response = await client.get("health", timeout=5)
    response.raise_for_status()
    health = response.json()
    if health.get("api_version") != 1:
        raise RuntimeError("MobileGym phone API v1 is required")
    return (str(health.get("commit") or "unknown"), health.get("jpeg_quality") is True,
            health.get("stability_grid_v1") is True)


@asynccontextmanager
async def remote_phones(
    url: str, key: str, count: int, *, retry_seconds: int | None = None, allow_partial: bool = False,
):
    validate_service(url, key)
    async with httpx.AsyncClient(
        base_url=url, timeout=httpx.Timeout(95, connect=5), trust_env=False,
    ) as client:
        if retry_seconds is None:
            retry_seconds = POOL_RETRY_SECONDS
        deadline = time.monotonic() + retry_seconds
        while True:
            # Never wait for capacity while holding a partial pool. Two jobs
            # starting together could otherwise block each other indefinitely.
            async with AsyncExitStack() as leases:
                phones = []

                async def acquire() -> RemotePhone:
                    phone = RemotePhone(client, key, retry_seconds=retry_seconds)
                    await phone.allocate()
                    leases.push_async_callback(phone.close)
                    return phone

                try:
                    # The shared CI bridge replaces several parallel launches.
                    # Admit at most two pages at a time and settle both requests
                    # before deciding whether to use or release a partial pool.
                    width = 2 if allow_partial else 1
                    while len(phones) < count:
                        size = min(width, count - len(phones))
                        results = await asyncio.gather(
                            *(acquire() for _ in range(size)), return_exceptions=True,
                        )
                        busy = None
                        for result in results:
                            if isinstance(result, PhoneError) and result.status == 429:
                                busy = result
                            elif isinstance(result, BaseException):
                                raise result
                            else:
                                phones.append(result)
                        if busy:
                            if allow_partial and phones:
                                break
                            raise busy
                except (PhoneError, httpx.ConnectError, httpx.ConnectTimeout) as exc:
                    delay = _retry_delay(exc, deadline)
                    if delay is None:
                        raise
                else:
                    info = await _service_info(client)
                    for phone in phones:
                        phone.commit, phone.jpeg_quality, phone.stability_grid_v1 = info
                    yield phones
                    return
            await asyncio.sleep(delay)
