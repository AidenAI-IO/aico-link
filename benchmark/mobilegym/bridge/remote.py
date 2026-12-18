"""MobileGym v1 client. Each Bridge slot owns one browser lease."""

from __future__ import annotations

import asyncio
import logging
import time
from contextlib import AsyncExitStack, asynccontextmanager
from typing import Any
from urllib.parse import urlsplit
from uuid import uuid4

import httpx

from .actions import action_to_dict

logger = logging.getLogger(__name__)
LEASE_SECONDS = 600
POOL_RETRY_SECONDS = 60


class PhoneError(RuntimeError):
    def __init__(self, operation: str, status: int, retry_after: str = ""):
        self.status = status
        self.retry_after = retry_after
        super().__init__(f"MobileGym {operation} returned HTTP {status}")


class RemotePhone:
    def __init__(self, client: httpx.AsyncClient, key: str):
        self.commit = ""
        self._client = client
        self._key = key
        self._path = ""
        self._token = ""
        self._renew_at = 0.0
        self._request_lock = asyncio.Lock()

    async def _send(self, method: str, endpoint: str, body=None) -> httpx.Response:
        # A phone accepts one operation at a time, including Launcher renewals.
        async with self._request_lock:
            return await self._send_locked(method, endpoint, body)

    async def _send_locked(self, method: str, endpoint: str, body) -> httpx.Response:
        create = method == "POST" and not endpoint
        path = "v1/sessions" if create else self._path + endpoint
        token = self._key if create else self._token
        started = time.monotonic()
        try:
            response = await self._client.request(
                method, path, json=body, headers={"Authorization": f"Bearer {token}"}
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
        return response

    async def allocate(self) -> None:
        started = time.monotonic()
        lease = (await self._send("POST", "", {"ttl_sec": LEASE_SECONDS})).json()
        self._path = "v1/sessions/" + lease["id"]
        self._token = lease["token"]
        self._renew_at = started + LEASE_SECONDS / 2

    async def close(self) -> None:
        if not self._path:
            return
        try:
            await self._send("DELETE", "")
        except PhoneError as exc:
            if exc.status != 404:
                raise
        self._path = self._token = ""

    async def keep_alive(self) -> None:
        """Launcher chats can leave an active screen idle for more than one lease."""
        while True:
            await asyncio.sleep(LEASE_SECONDS / 3)
            try:
                if time.monotonic() < self._renew_at:
                    continue
                await self._send("POST", "/renew", {"ttl_sec": LEASE_SECONDS})
                self._renew_at = time.monotonic() + LEASE_SECONDS / 2
            except PhoneError as exc:
                if exc.status == 404:
                    return
                logger.warning("Phone lease renewal returned HTTP %s", exc.status)
            except (httpx.HTTPError, TimeoutError):
                logger.warning("Could not renew idle phone lease")

    async def _request(self, method: str, endpoint: str, body=None) -> httpx.Response:
        # BridgeEpisodeState serializes calls for this phone. Renew on use so
        # idle slots eventually return capacity without a background heartbeat.
        started = time.monotonic()
        if started >= self._renew_at:
            await self._send("POST", "/renew", {"ttl_sec": LEASE_SECONDS})
            self._renew_at = started + LEASE_SECONDS / 2
        return await self._send(method, endpoint, body)

    async def reset(self, app_ids: list[str] | None = None) -> None:
        body = {"app_ids": app_ids or []}
        try:
            await self._request("POST", "/reset", body)
        except PhoneError as exc:
            if exc.status != 404:
                raise
            # Only an episode boundary may replace an expired phone.
            await self.allocate()
            if self.commit:
                try:
                    if self.commit != await _service_commit(self._client):
                        raise RuntimeError("MobileGym version changed. Restart the bridge before continuing.")
                except BaseException:
                    await self.close()
                    raise
            await self._send("POST", "/reset", body)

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
        await self._request("POST", "/actions", {"type": "AWAKE", "value": app_id})
        if (await self.get_route()).get("app") != app_id:
            raise RuntimeError(f"MobileGym failed to open {app_id}")

    async def get_state(self):
        return (await self._request("GET", "/state")).json()

    async def get_route(self):
        return (await self._request("GET", "/route")).json()

    async def capture_png(self) -> bytes:
        return (await self._request("GET", "/screenshot?format=png")).content

    async def scroll_top(self) -> float | None:
        return (await self._request("GET", "/scroll")).json()["scroll_top"]

    async def get_observation(self):
        return {"screenshot_bytes": (await self._request("GET", "/screenshot")).content}

    async def step(self, action: Any):
        payload = action_to_dict(action)
        if payload["action_type"] == "WAIT":
            await asyncio.sleep(payload["data"]["value"])
            return {"observation": await self.get_observation()}
        body = {"type": payload["action_type"], **payload["data"]}
        frame = await self._request("POST", "/actions", body)
        return {"observation": {"screenshot_bytes": frame.content}}


def validate_service(url: str, key: str) -> None:
    if not url:
        raise ValueError("Set MOBILEGYM_PHONE_API_URL to the MobileGym API root")
    parsed = urlsplit(url)
    if (parsed.scheme not in {"http", "https"} or not parsed.hostname
            or parsed.username is not None or parsed.query or parsed.fragment):
        raise ValueError("Provide an HTTP(S) MobileGym API URL without credentials, query or fragment")
    if not key or not key.isascii() or any(c.isspace() for c in key):
        raise ValueError("Set MOBILEGYM_API_KEY to the service key")


async def _service_commit(client: httpx.AsyncClient) -> str:
    response = await client.get("health", timeout=5)
    response.raise_for_status()
    health = response.json()
    if health.get("api_version") != 1:
        raise RuntimeError("MobileGym phone API v1 is required")
    return str(health.get("commit") or "unknown")


@asynccontextmanager
async def remote_phones(url: str, key: str, count: int, *, retry_seconds: int | None = None):
    validate_service(url, key)
    async with httpx.AsyncClient(
        base_url=url, timeout=httpx.Timeout(95, connect=5), trust_env=False,
    ) as client:
        deadline = time.monotonic() + (POOL_RETRY_SECONDS if retry_seconds is None else retry_seconds)
        while True:
            # Never wait for capacity while holding a partial pool. Two jobs
            # starting together could otherwise block each other indefinitely.
            async with AsyncExitStack() as leases:
                phones = [RemotePhone(client, key) for _ in range(count)]
                try:
                    for phone in phones:
                        await phone.allocate()
                        leases.push_async_callback(phone.close)
                except (httpx.ConnectError, httpx.ConnectTimeout):
                    # A new API container or SSH tunnel may still be coming up.
                    # A failed connection has not submitted a lease request.
                    delay = 3
                    if time.monotonic() + delay > deadline:
                        raise
                except PhoneError as exc:
                    # Only retry explicit admission refusals. A timeout or an
                    # action failure may have already changed the phone.
                    if exc.status != 429 and not (exc.status == 503 and exc.retry_after):
                        raise
                    delay = max(1, int(exc.retry_after)) if exc.retry_after.isdecimal() else 1
                    if time.monotonic() + delay > deadline:
                        raise
                    logger.info("MobileGym capacity unavailable, retrying in %ds", delay)
                else:
                    commit = await _service_commit(client)
                    for phone in phones:
                        phone.commit = commit
                    yield phones
                    return
            await asyncio.sleep(delay)
