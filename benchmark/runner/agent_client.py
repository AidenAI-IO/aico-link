from __future__ import annotations
import dataclasses as dc
import http.client
import json
import socket
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from typing import Any


class AgentTimeoutError(TimeoutError):
    def __init__(self, message: str = "", *, request_id: str | None = None):
        super().__init__(message)
        self.request_id = request_id


class AgentRequestError(RuntimeError):
    def __init__(
        self,
        message: str = "",
        *,
        request_id: str | None = None,
        status_code: int | None = None,
        episode_id: str | None = None,
    ):
        super().__init__(message)
        self.request_id = request_id
        self.status_code = status_code
        self.episode_id = episode_id


class AgentSemanticError(AgentRequestError):
    """The agent rejected a well-formed request because its semantic result was invalid."""


def _parse_json_response(
    body_bytes: bytes,
    endpoint: str,
    *,
    request_id: str | None = None,
) -> Any:
    try:
        return json.loads(body_bytes)
    except json.JSONDecodeError as exc:
        raise AgentRequestError(
            f"{endpoint} returned invalid JSON: {exc}", request_id=request_id
        ) from exc


@dc.dataclass
class ChatResponse:
    response: str
    history: list[dict[str, Any]]
    episode_id: str | None = None


def _chat_episode_id(body: dict[str, Any]) -> str | None:
    """Prefer request-scoped events: context-backed history drops episode IDs."""
    explicit = body.get("episode_id")
    if isinstance(explicit, str) and explicit.strip():
        return explicit.strip()
    for field in ("messages", "history"):
        messages = body.get(field)
        if not isinstance(messages, list):
            continue
        ids = {
            message["episode_id"].strip()
            for message in messages
            if isinstance(message, dict)
            and isinstance(message.get("episode_id"), str)
            and message["episode_id"].strip()
        }
        if field == "messages" or ids:
            return next(iter(ids)) if len(ids) == 1 else None
    return None


@dc.dataclass
class ToolInvokeResult:
    output: str
    is_error: bool
    duration_ms: int


_TERMINAL_AGENT_TASK_STATUSES = frozenset({"completed", "failed", "cancelled"})


def _agent_task_terminal(task: Any) -> bool:
    if not isinstance(task, dict):
        return False
    status = str(task.get("status") or "").strip().lower()
    return status in _TERMINAL_AGENT_TASK_STATUSES


def _agent_task_settled(task: Any) -> bool:
    if not isinstance(task, dict):
        return False
    return _agent_task_terminal(task) or task.get("pending_user_action") is not None


class AgentClient:
    def __init__(
        self,
        base_url: str = "http://localhost:8080",
        default_timeout_sec: int = 180,
        benchmark_token: str = "",
    ):
        self.base_url = base_url.rstrip("/")
        self._default_timeout = default_timeout_sec
        self._benchmark_token = str(benchmark_token or "").strip()
        self._pending_chat_request_ids: set[str] = set()
        self._pending_agent_task_ids: set[str] = set()
        self._incomplete_episode_task_ids: set[str] = set()
        self._last_episodes_has_more: bool = False
        self._last_episodes_has_more_known: bool = False

    def _post(
        self,
        path: str,
        payload: dict[str, Any] | None = None,
        timeout: int = 30,
        headers: dict[str, str] | None = None,
    ) -> tuple[int, bytes]:
        data = json.dumps(payload or {}, ensure_ascii=False).encode("utf-8")
        request_headers = {"Content-Type": "application/json"}
        if headers:
            request_headers.update(headers)
        return self._post_bytes(path, data, request_headers, timeout)

    def _post_bytes(
        self, path: str, data: bytes, request_headers: dict[str, str], timeout: int
    ) -> tuple[int, bytes]:
        req = urllib.request.Request(
            f"{self.base_url}{path}",
            data=data,
            headers=request_headers,
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.status, resp.read()
        except socket.timeout as e:
            raise AgentTimeoutError(str(e)) from e
        except urllib.error.HTTPError as e:
            body = b""
            try:
                body = e.read()
            except Exception:
                pass
            error_type = AgentSemanticError if e.code == 422 else AgentRequestError
            raise error_type(
                f"HTTP {e.code}: {body[:200]!r}", status_code=e.code
            ) from e
        except urllib.error.URLError as e:
            if isinstance(e.reason, socket.timeout):
                raise AgentTimeoutError(str(e)) from e
            raise AgentRequestError(str(e)) from e
        except (ConnectionResetError, ConnectionError, OSError, http.client.HTTPException) as e:
            raise AgentRequestError(str(e)) from e

    def _get(self, path: str, timeout: float = 5) -> tuple[int, bytes]:
        req = urllib.request.Request(f"{self.base_url}{path}", method="GET")
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.status, resp.read()
        except socket.timeout as e:
            raise AgentTimeoutError(str(e)) from e
        except urllib.error.HTTPError as e:
            raise AgentRequestError(f"HTTP {e.code}", status_code=e.code) from e
        except urllib.error.URLError as e:
            if isinstance(e.reason, socket.timeout):
                raise AgentTimeoutError(str(e)) from e
            raise AgentRequestError(str(e)) from e
        except (ConnectionResetError, ConnectionError, OSError, http.client.HTTPException) as e:
            raise AgentRequestError(str(e)) from e

    def _delete(self, path: str, timeout: int = 10) -> tuple[int, bytes]:
        req = urllib.request.Request(f"{self.base_url}{path}", method="DELETE")
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return resp.status, resp.read()
        except socket.timeout as e:
            raise AgentTimeoutError(str(e)) from e
        except urllib.error.HTTPError as e:
            raise AgentRequestError(f"HTTP {e.code}", status_code=e.code) from e
        except urllib.error.URLError as e:
            if isinstance(e.reason, socket.timeout):
                raise AgentTimeoutError(str(e)) from e
            raise AgentRequestError(str(e)) from e
        except (ConnectionResetError, ConnectionError, OSError, http.client.HTTPException) as e:
            raise AgentRequestError(str(e)) from e

    def health(self) -> bool:
        try:
            status, _ = self._get("/api/tools", timeout=5)
            return status == 200
        except (AgentRequestError, AgentTimeoutError):
            return False

    def device_type(self) -> str:
        status, body_bytes = self._get("/api/phone-bridge/status", timeout=5)
        if status != 200:
            raise AgentRequestError(f"phone bridge status returned {status}")
        body = json.loads(body_bytes)
        return str(body.get("device_type") or "").strip() if isinstance(body, dict) else ""

    def clear_history(self, timeout: int = 30) -> None:
        self._post("/api/clear", timeout=timeout)

    def seed_memory(self, memory: dict[str, Any], timeout: int = 30) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/seed_memory", memory, timeout=timeout, headers=headers
        )
        if status != 200:
            raise AgentRequestError(f"seed_memory returned {status}")
        body = json.loads(body_bytes)
        return body if isinstance(body, dict) else {}

    def read_shared_file(self, name: str, timeout: int = 30) -> bytes | None:
        """Return a shared file's content, or None when it does not exist."""
        try:
            return self._get(f"/share/{urllib.parse.quote(name)}", timeout=timeout)[1]
        except AgentRequestError as e:
            if e.status_code == 404:
                return None
            raise

    def upload_shared_file(self, name: str, data: bytes, timeout: int = 60) -> dict[str, Any]:
        """Share a file with the Agent through the same endpoint as the Web UI."""
        if any(char in name for char in "\\\r\n"):
            raise ValueError(f"unsupported shared file name: {name!r}")
        quoted = name.replace('"', '\\"')
        boundary = uuid.uuid4().hex
        body = b"".join((
            f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{quoted}"\r\n'
            "Content-Type: application/octet-stream\r\n\r\n".encode("utf-8"),
            data,
            f"\r\n--{boundary}--\r\n".encode("ascii"),
        ))
        status, body_bytes = self._post_bytes(
            "/api/files", body, {"Content-Type": f"multipart/form-data; boundary={boundary}"}, timeout
        )
        if status != 201:
            raise AgentRequestError(f"shared file upload returned {status}")
        result = _parse_json_response(body_bytes, "shared file upload")
        if result.get("name") != name:
            raise AgentRequestError(f"shared file {name!r} was published as {result.get('name')!r}")
        return result

    def seed_episode(self, episode: dict[str, Any], timeout: int = 30) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/seed_episode", episode, timeout=timeout, headers=headers
        )
        if status != 200:
            raise AgentRequestError(f"seed_episode returned {status}")
        body = _parse_json_response(body_bytes, "seed_episode")
        return body if isinstance(body, dict) else {}

    def seed_session_chunk(self, chunk: dict[str, Any], timeout: int = 30) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/seed_session_chunk", chunk, timeout=timeout, headers=headers
        )
        if status != 200:
            raise AgentRequestError(f"seed_session_chunk returned {status}")
        body = _parse_json_response(body_bytes, "seed_session_chunk")
        return body if isinstance(body, dict) else {}

    def process_episode_memory(
        self, episode_id: str, timeout: int = 90
    ) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/episode-memory/process",
            {"episode_id": episode_id},
            timeout=timeout,
            headers=headers,
        )
        if status != 200:
            raise AgentRequestError(f"episode-memory process returned {status}")
        body = _parse_json_response(body_bytes, "episode-memory process")
        return body if isinstance(body, dict) else {}

    def seed_notification(self, events: list[dict[str, Any]], timeout: int = 30) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/seed_notification",
            {"events": list(events)}, timeout=timeout, headers=headers
        )
        if status != 200:
            raise AgentRequestError(f"seed_notification returned {status}")
        body = _parse_json_response(body_bytes, "seed_notification")
        return body if isinstance(body, dict) else {}

    def process_notification_memory(self, timeout: int = 90) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/notification-memory/process", {},
            timeout=timeout, headers=headers
        )
        if status != 200:
            error_type = AgentSemanticError if status == 422 else AgentRequestError
            raise error_type(
                f"notification-memory process returned {status}",
                status_code=status,
            )
        body = _parse_json_response(body_bytes, "notification-memory process")
        return body if isinstance(body, dict) else {}

    def set_phone_bridge_state(
        self, state: dict[str, Any], timeout: int = 30
    ) -> dict[str, Any]:
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        status, body_bytes = self._post(
            "/api/benchmark/phone_bridge_state",
            state,
            timeout=timeout,
            headers=headers,
        )
        if status != 200:
            raise AgentRequestError(f"phone_bridge_state returned {status}")
        body = _parse_json_response(body_bytes, "phone_bridge_state")
        return body if isinstance(body, dict) else {}

    def get_history(self) -> list[dict[str, Any]]:
        status, body_bytes = self._get("/api/history", timeout=5)
        if status != 200:
            raise AgentRequestError(f"history returned {status}")
        body = json.loads(body_bytes)
        return body if isinstance(body, list) else []

    def list_tools(self) -> list[dict[str, Any]]:
        status, body_bytes = self._get("/api/tools", timeout=5)
        if status != 200:
            raise AgentRequestError(f"tools returned {status}")
        body = json.loads(body_bytes)
        tools = body.get("tools") if isinstance(body, dict) else None
        return tools if isinstance(tools, list) else []

    def get_episode(self, episode_id: str) -> dict[str, Any]:
        encoded_id = urllib.parse.quote(str(episode_id), safe="")
        status, body_bytes = self._get(f"/api/episodes/{encoded_id}", timeout=5)
        if status != 200:
            raise AgentRequestError(f"episode returned {status}")
        body = json.loads(body_bytes)
        episode = body.get("episode") if isinstance(body, dict) else None
        if not isinstance(episode, dict):
            raise AgentRequestError("episode response did not contain an episode object")
        return episode

    def list_episodes(
        self,
        *,
        task_id: str | None = None,
        limit: int = 20,
        offset: int = 0,
        timeout: float = 5,
    ) -> list[dict[str, Any]]:
        params: dict[str, str] = {"limit": str(max(1, int(limit)))}
        if task_id is not None and str(task_id).strip():
            params["task_id"] = str(task_id).strip()
        if offset > 0:
            params["offset"] = str(int(offset))
        query = urllib.parse.urlencode(params)
        status, body_bytes = self._get(f"/api/episodes?{query}", timeout=timeout)
        if status != 200:
            raise AgentRequestError(f"episodes returned {status}")
        body = _parse_json_response(body_bytes, "episodes")
        if isinstance(body, dict):
            self._last_episodes_has_more = bool(body.get("has_more"))
            self._last_episodes_has_more_known = "has_more" in body
            episodes = body.get("episodes")
        else:
            self._last_episodes_has_more = False
            self._last_episodes_has_more_known = False
            episodes = None
        return [item for item in episodes if isinstance(item, dict)] if isinstance(episodes, list) else []

    def list_agent_tasks(self, timeout: float = 5) -> list[dict[str, Any]]:
        status, body_bytes = self._get("/api/agent-tasks", timeout=timeout)
        if status != 200:
            raise AgentRequestError(f"agent-tasks returned {status}")
        body = _parse_json_response(body_bytes, "agent-tasks")
        tasks = body.get("tasks") if isinstance(body, dict) else None
        return [item for item in tasks if isinstance(item, dict)] if isinstance(tasks, list) else []

    def get_agent_task(self, task_id: str, timeout: float = 5) -> dict[str, Any]:
        encoded_id = urllib.parse.quote(str(task_id), safe="")
        status, body_bytes = self._get(f"/api/agent-tasks/{encoded_id}", timeout=timeout)
        if status != 200:
            raise AgentRequestError(f"agent-task returned {status}", status_code=status)
        body = _parse_json_response(body_bytes, "agent-task")
        if not isinstance(body, dict) or not isinstance(body.get("task"), dict):
            raise AgentRequestError("agent-task response did not contain a task object")
        return body

    def cancel_agent_task(self, task_id: str, timeout: int = 10) -> dict[str, Any]:
        encoded_id = urllib.parse.quote(str(task_id), safe="")
        status, body_bytes = self._delete(f"/api/agent-tasks/{encoded_id}", timeout=timeout)
        if status != 200:
            raise AgentRequestError(f"cancel agent-task returned {status}", status_code=status)
        body = _parse_json_response(body_bytes, "cancel agent-task")
        return body if isinstance(body, dict) else {}

    def wait_for_agent_tasks(
        self,
        task_ids: list[str],
        timeout_sec: float,
        *,
        poll_sec: float = 0.25,
    ) -> list[dict[str, Any]]:
        """Poll delegated background tasks until all settle (terminal or waiting for user)."""
        ordered_ids = list(dict.fromkeys(str(tid).strip() for tid in task_ids if str(tid).strip()))
        if not ordered_ids:
            return []
        deadline = time.monotonic() + max(0.0, float(timeout_sec))
        snapshots: dict[str, dict[str, Any]] = {}

        def _mark_unfinished_and_cancel() -> list[str]:
            unfinished = [
                tid for tid in ordered_ids
                if tid not in snapshots or not _agent_task_settled(snapshots[tid].get("task"))
            ]
            for tid in unfinished:
                self._pending_agent_task_ids.add(tid)
                try:
                    self.cancel_agent_task(tid, timeout=5)
                except (AgentTimeoutError, AgentRequestError):
                    pass
            return unfinished

        while True:
            all_settled = True
            for tid in ordered_ids:
                existing = snapshots.get(tid)
                if existing is not None and _agent_task_settled(existing.get("task")):
                    continue
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    all_settled = False
                    break
                try:
                    detail = self.get_agent_task(tid, timeout=min(5.0, remaining))
                except AgentTimeoutError:
                    all_settled = False
                    continue
                except AgentRequestError as exc:
                    if exc.status_code is not None and 400 <= exc.status_code < 500:
                        _mark_unfinished_and_cancel()
                        exc.task_ids = ordered_ids
                        exc.task_snapshots = [snapshots[t] for t in ordered_ids if t in snapshots]
                        raise
                    all_settled = False
                    continue
                snapshots[tid] = detail
                if not _agent_task_settled(detail.get("task")):
                    all_settled = False
            now = time.monotonic()
            if all_settled and now <= deadline:
                for tid in ordered_ids:
                    self._pending_agent_task_ids.discard(tid)
                return [snapshots[tid] for tid in ordered_ids if tid in snapshots]
            if now >= deadline:
                unfinished = _mark_unfinished_and_cancel()
                summary_ids = unfinished or ordered_ids
                exc = AgentTimeoutError(
                    f"delegated agent task(s) did not complete within {timeout_sec:.1f}s: {', '.join(summary_ids)}"
                )
                exc.task_ids = ordered_ids
                exc.task_snapshots = [snapshots[tid] for tid in ordered_ids if tid in snapshots]
                raise exc
            time.sleep(min(max(0.05, poll_sec), max(0.0, deadline - now)))

    def fetch_task_episodes(
        self,
        task_id: str,
        *,
        wait_sec: float = 3.0,
        poll_sec: float = 0.2,
    ) -> list[dict[str, Any]]:
        """Read committed episodes for a background task, paginating all pages."""
        page_limit = 50
        max_pages = 20
        deadline = time.monotonic() + max(0.0, float(wait_sec))
        entries: list[dict[str, Any]] = []
        truncated = False
        while True:
            collected: list[dict[str, Any]] = []
            seen_ids: set[str] = set()
            page_truncated = False
            offset = 0
            try:
                for page_num in range(max_pages):
                    self._last_episodes_has_more = False
                    self._last_episodes_has_more_known = False
                    if offset == 0:
                        page = self.list_episodes(task_id=task_id, limit=page_limit, timeout=5)
                    else:
                        page = self.list_episodes(
                            task_id=task_id, limit=page_limit, offset=offset, timeout=5
                        )
                    added = 0
                    for item in page:
                        item_task_id = str(item.get("task_id") or "").strip()
                        if item_task_id and item_task_id != task_id:
                            page_truncated = True
                            continue
                        ep_id = str(item.get("id") or "").strip()
                        if ep_id and ep_id in seen_ids:
                            continue
                        if ep_id:
                            seen_ids.add(ep_id)
                        collected.append(item)
                        added += 1
                    if self._last_episodes_has_more_known:
                        if not self._last_episodes_has_more:
                            break
                        if added == 0 or page_num + 1 >= max_pages:
                            page_truncated = True
                            break
                        offset += len(page)
                    else:
                        if len(page) >= page_limit:
                            page_truncated = True
                        break
            except (AgentTimeoutError, AgentRequestError):
                page_truncated = True
            if not page_truncated:
                entries = collected
                truncated = False
            else:
                if not entries:
                    entries = collected
                elif collected:
                    # Retain previously fetched pages when a partial retry stops
                    # earlier, while refreshing matching IDs and adding new ones.
                    merged_entries = list(entries)
                    index_by_id = {
                        str(item.get("id") or "").strip(): idx
                        for idx, item in enumerate(merged_entries)
                        if str(item.get("id") or "").strip()
                    }
                    for item in collected:
                        ep_id = str(item.get("id") or "").strip()
                        if ep_id and ep_id in index_by_id:
                            merged_entries[index_by_id[ep_id]] = item
                        else:
                            if ep_id:
                                index_by_id[ep_id] = len(merged_entries)
                            merged_entries.append(item)
                    entries = merged_entries
                truncated = True
            if (
                entries
                and not page_truncated
                and all(str(item.get("status") or "").strip().lower() != "running" for item in entries)
            ):
                break
            now = time.monotonic()
            if now >= deadline:
                break
            time.sleep(min(max(0.05, poll_sec), max(0.0, deadline - now)))
        episodes: list[dict[str, Any]] = []
        for entry in entries:
            ep_id = str(entry.get("id") or "").strip()
            if not ep_id:
                continue
            try:
                ep = self.get_episode(ep_id)
            except (AgentTimeoutError, AgentRequestError):
                truncated = True
                continue
            ep_task_id = str(ep.get("task_id") or "").strip()
            if ep_task_id != task_id:
                truncated = True
                continue
            if str(ep.get("status") or "").strip().lower() == "running":
                truncated = True
            episodes.append(ep)
        if truncated:
            self._incomplete_episode_task_ids.add(task_id)
        else:
            self._incomplete_episode_task_ids.discard(task_id)
        return episodes

    def worker_chat(
        self,
        message: str,
        timeout_sec: int | None = None,
        attachments: list[dict[str, Any]] | None = None,
    ) -> ChatResponse:
        """Send a prompt directly to a Worker execution runtime (benchmark-only)."""
        submitted = self.submit_worker_chat(message, timeout_sec, attachments)
        if isinstance(submitted, ChatResponse):
            return submitted
        return self.wait_chat(submitted, timeout_sec)

    def submit_worker_chat(
        self,
        message: str,
        timeout_sec: int | None = None,
        attachments: list[dict[str, Any]] | None = None,
    ) -> str | ChatResponse:
        request_id = f"benchmark-{uuid.uuid4().hex}"
        payload: dict[str, Any] = {"message": message, "request_id": request_id}
        if attachments:
            payload["attachments"] = attachments
        headers = {}
        if self._benchmark_token:
            headers["Authorization"] = f"Bearer {self._benchmark_token}"
        try:
            status, body_bytes = self._post(
                "/api/benchmark/worker_chat",
                payload,
                timeout=timeout_sec or self._default_timeout,
                headers=headers,
            )
        except (AgentTimeoutError, AgentRequestError) as exc:
            exc.request_id = request_id
            self._pending_chat_request_ids.add(request_id)
            raise
        if status != 200:
            raise AgentRequestError(f"worker_chat returned {status}", request_id=request_id)
        body = json.loads(body_bytes)
        response_request_id = str(body.get("request_id") or "").strip()
        if response_request_id:
            return response_request_id
        return ChatResponse(
            response=body.get("response", ""),
            history=body.get("history", []),
            episode_id=_chat_episode_id(body),
        )

    def chat(
        self,
        message: str,
        timeout_sec: int | None = None,
        attachments: list[dict[str, Any]] | None = None,
    ) -> ChatResponse:
        submitted = self.submit_chat(message, timeout_sec, attachments)
        if isinstance(submitted, ChatResponse):
            return submitted
        return self.wait_chat(submitted, timeout_sec)

    def submit_chat(
        self,
        message: str,
        timeout_sec: int | None = None,
        attachments: list[dict[str, Any]] | None = None,
    ) -> str | ChatResponse:
        """Submit without waiting for completion; legacy synchronous servers still work."""
        request_id = f"benchmark-{uuid.uuid4().hex}"
        payload: dict[str, Any] = {"message": message, "request_id": request_id}
        if attachments:
            payload["attachments"] = attachments
        try:
            status, body_bytes = self._post(
                "/api/chat", payload, timeout=timeout_sec or self._default_timeout
            )
        except (AgentTimeoutError, AgentRequestError) as exc:
            exc.request_id = request_id
            self._pending_chat_request_ids.add(request_id)
            raise
        if status != 200:
            raise AgentRequestError(f"chat returned {status}", request_id=request_id)
        body = json.loads(body_bytes)

        # Async mode: agent returns request_id, long poll for completion.
        response_request_id = str(body.get("request_id") or "").strip()
        if response_request_id:
            return response_request_id

        return ChatResponse(
            response=body.get("response", ""),
            history=body.get("history", []),
            episode_id=_chat_episode_id(body),
        )

    def wait_chat(self, request_id: str, timeout_sec: int | None = None) -> ChatResponse:
        return self._wait_for_chat_result(request_id, timeout_sec)

    def fixture_state(self, environment_url: str, token: str, *, freeze: bool = False) -> dict[str, Any]:
        suffix = "/api/collaboration/freeze" if freeze else "/api/collaboration/state"
        req = urllib.request.Request(environment_url.rstrip("/") + suffix,
            data=b"{}" if freeze else None,
            headers={"X-Aico-Fixture-Control": token, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as response:
            return json.load(response)["data"]

    def fixture_release(self, environment_url: str, token: str, gate: str, watermark: dict[str, int]) -> None:
        payload = json.dumps({"gate": gate, "daemon_watermark": watermark}).encode("utf-8")
        req = urllib.request.Request(environment_url.rstrip("/") + "/api/collaboration/release",
            data=payload, headers={"Content-Type": "application/json", "X-Aico-Fixture-Control": token})
        with urllib.request.urlopen(req, timeout=10) as response:
            if not json.load(response).get("ok"):
                raise AgentRequestError("fixture gate was not released")

    def collaboration_status(self, *, barrier: bool = False) -> dict[str, Any]:
        path = "/api/benchmark/collaboration" + ("?barrier=1" if barrier else "")
        req = urllib.request.Request(self.base_url + path, headers={
            "X-Aico-Benchmark-Token": self._benchmark_token,
        })
        with urllib.request.urlopen(req, timeout=10) as response:
            return json.load(response)

    def open_collaboration_events(self, cursor: str = "", timeout: float = 15):
        headers = {"X-Aico-Benchmark-Token": self._benchmark_token}
        path = "/api/benchmark/collaboration/events"
        if cursor:
            headers["Last-Event-ID"] = cursor
        else:
            path += "?since=latest"
        return urllib.request.urlopen(urllib.request.Request(self.base_url + path, headers=headers), timeout=timeout)

    def _wait_for_chat_result(
        self, request_id: str, timeout_sec: int | None = None
    ) -> ChatResponse:
        """Long poll /api/chat/result?wait=true until the task completes."""
        timeout = timeout_sec or self._default_timeout
        encoded_id = urllib.parse.quote(request_id, safe="")
        try:
            status, body_bytes = self._get(
                f"/api/chat/result?request_id={encoded_id}&wait=true",
                timeout=timeout,
            )
        except (AgentTimeoutError, AgentRequestError) as exc:
            exc.request_id = request_id
            self._pending_chat_request_ids.add(request_id)
            raise
        if status != 200:
            raise AgentRequestError(
                f"chat/result returned {status}", request_id=request_id
            )
        body = json.loads(body_bytes)

        result_status = body.get("status")
        if result_status == "error":
            raise AgentRequestError(
                f"chat failed: {body.get('error', 'unknown')}",
                request_id=request_id,
                episode_id=_chat_episode_id(body),
            )
        if result_status == "not_found":
            raise AgentRequestError(f"chat result not found for {request_id}")
        if result_status != "complete":
            raise AgentRequestError(
                f"unexpected status from wait=true: {result_status}"
            )

        return ChatResponse(
            response=body.get("response", ""),
            history=body.get("history", []),
            episode_id=_chat_episode_id(body),
        )

    def chat_episode_id(self, request_id: str) -> str | None:
        """Read available correlation evidence, including for a timed-out request."""
        encoded_id = urllib.parse.quote(request_id, safe="")
        status, payload = self._get(f"/api/chat/result?request_id={encoded_id}", timeout=5)
        if status != 200:
            raise AgentRequestError(f"chat/result returned {status}", request_id=request_id)
        body = _parse_json_response(payload, "chat/result", request_id=request_id)
        return _chat_episode_id(body) if isinstance(body, dict) else None

    def chat_result_messages(self, request_id: str, timeout: float = 5) -> list[dict[str, Any]]:
        """Read request-scoped messages recorded so far, including for a timed-out request."""
        encoded_id = urllib.parse.quote(request_id, safe="")
        status, payload = self._get(f"/api/chat/result?request_id={encoded_id}", timeout=timeout)
        if status != 200:
            raise AgentRequestError(f"chat/result returned {status}", request_id=request_id)
        body = _parse_json_response(payload, "chat/result", request_id=request_id)
        if not isinstance(body, dict):
            return []
        for field in ("messages", "history"):
            msgs = body.get(field)
            if isinstance(msgs, list) and msgs:
                return [m for m in msgs if isinstance(m, dict)]
        return []

    def cancel_chat(self, request_id: str, timeout: int = 15) -> str:
        status, body_bytes = self._post(
            "/api/chat/cancel",
            {"request_id": request_id},
            timeout=timeout,
        )
        if status != 200:
            raise AgentRequestError(
                f"chat/cancel returned {status}", request_id=request_id
            )
        body = _parse_json_response(
            body_bytes, "chat/cancel", request_id=request_id
        )
        return str(body.get("status") or "") if isinstance(body, dict) else ""

    def chat_result_status(self, request_id: str, timeout: int = 5) -> str:
        encoded_id = urllib.parse.quote(request_id, safe="")
        status, body_bytes = self._get(
            f"/api/chat/result?request_id={encoded_id}", timeout=timeout
        )
        if status != 200:
            raise AgentRequestError(
                f"chat/result returned {status}", request_id=request_id
            )
        body = _parse_json_response(
            body_bytes, "chat/result", request_id=request_id
        )
        return str(body.get("status") or "") if isinstance(body, dict) else ""

    def invoke_tool(
        self,
        name: str,
        args: dict[str, Any],
        timeout: int = 90,
        benchmark_task_id: str | None = None,
    ) -> ToolInvokeResult:
        headers = {}
        if str(benchmark_task_id or "").strip():
            headers["benchmark-task-id"] = str(benchmark_task_id).strip()
        status, body_bytes = self._post(
            f"/api/tools/{name}", {"input": args}, timeout=timeout, headers=headers
        )
        if status != 200:
            raise AgentRequestError(f"invoke {name} returned {status}")
        body = json.loads(body_bytes)
        return ToolInvokeResult(
            output=body.get("output", ""),
            is_error=bool(body.get("is_error")),
            duration_ms=int(body.get("duration_ms", 0)),
        )

    def recover_after_timeout(
        self,
        timeout_sec: int = 90,
        poll_sec: float = 3.0,
    ) -> bool:
        """Cancel timed-out chats, wait for terminal state, then clear history."""
        deadline = time.monotonic() + max(0, timeout_sec)
        pending_request_ids = list(
            getattr(self, "_pending_chat_request_ids", set())
        )
        for request_id in pending_request_ids:
            cancel_sent = False
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                if not cancel_sent:
                    try:
                        self.cancel_chat(
                            request_id,
                            timeout=min(15, max(1, int(remaining))),
                        )
                        cancel_sent = True
                    except (AgentTimeoutError, AgentRequestError):
                        time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                        continue
                try:
                    result_status = self.chat_result_status(
                        request_id,
                        timeout=min(5, max(1, int(remaining))),
                    )
                except (AgentTimeoutError, AgentRequestError):
                    if time.monotonic() >= deadline:
                        return False
                    time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                    continue
                if result_status in {"complete", "error", "canceled", "not_found"}:
                    self._pending_chat_request_ids.discard(request_id)
                    break
                if time.monotonic() >= deadline:
                    return False
                time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))

        pending_task_ids = list(
            getattr(self, "_pending_agent_task_ids", set())
        )
        for task_id in pending_task_ids:
            cancel_sent = False
            while True:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return False
                if not cancel_sent:
                    try:
                        self.cancel_agent_task(
                            task_id,
                            timeout=min(10, max(1, int(remaining))),
                        )
                        cancel_sent = True
                    except AgentRequestError as exc:
                        if exc.status_code == 404:
                            self._pending_agent_task_ids.discard(task_id)
                            break
                        time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                        continue
                    except AgentTimeoutError:
                        time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                        continue
                try:
                    detail = self.get_agent_task(
                        task_id,
                        timeout=min(5, max(1, int(remaining))),
                    )
                except AgentRequestError as exc:
                    if exc.status_code == 404:
                        self._pending_agent_task_ids.discard(task_id)
                        break
                    if time.monotonic() >= deadline:
                        return False
                    time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                    continue
                except AgentTimeoutError:
                    if time.monotonic() >= deadline:
                        return False
                    time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))
                    continue
                if _agent_task_terminal(detail.get("task")):
                    self._pending_agent_task_ids.discard(task_id)
                    break
                if time.monotonic() >= deadline:
                    return False
                time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))

        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return False
            try:
                self.clear_history(timeout=min(15, max(1, int(remaining))))
                return True
            except (AgentTimeoutError, AgentRequestError):
                if time.monotonic() >= deadline:
                    return False
                time.sleep(min(poll_sec, max(0, deadline - time.monotonic())))

    def close(self) -> None:
        # urllib doesn't keep persistent connections by default; nothing to clean up.
        pass
