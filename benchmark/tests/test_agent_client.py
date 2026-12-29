import json
import socket
import time
from unittest.mock import MagicMock, patch

import pytest

from runner.agent_client import (
    AgentClient,
    AgentRequestError,
    AgentSemanticError,
    AgentTimeoutError,
)


class FakeResponse:
    def __init__(self, status: int, body: dict):
        self.status = status
        self._body = json.dumps(body).encode("utf-8")

    def read(self):
        return self._body

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def _captured(seen, status=200, body=None):
    """Return a urlopen replacement that records the request and returns body."""
    def fake_urlopen(req, timeout=None):
        seen["url"] = req.full_url
        seen["method"] = req.get_method()
        seen["headers"] = {k.lower(): v for k, v in req.header_items()}
        try:
            seen["body"] = req.data.decode("utf-8") if req.data else ""
        except Exception:
            seen["body"] = ""
        seen["timeout"] = timeout
        return FakeResponse(status, body or {})
    return fake_urlopen


def test_clear_history_posts_correct_path():
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", _captured(seen, body={"status": "ok"})):
        client.clear_history()
    assert seen["method"] == "POST"
    assert seen["url"].endswith("/api/clear")


def test_chat_returns_response_and_history():
    history = [{"type": "assistant", "content": "done"}]
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen",
               _captured(seen, body={"response": "ok", "history": history})):
        resp = client.chat("请打开设置")
    assert seen["method"] == "POST"
    assert seen["url"].endswith("/api/chat")
    assert "请打开" in seen["body"]
    assert resp.response == "ok"
    assert resp.history == history


def test_chat_long_polls_async_result_until_complete():
    history = [
        {"type": "user", "content": "请打开设置"},
        {"type": "assistant", "content": "done"},
    ]
    seen = []
    responses = [
        FakeResponse(200, {"request_id": "req-1"}),
        FakeResponse(200, {
            "status": "complete", "response": "done", "history": history,
            "messages": [{"type": "assistant", "episode_id": "ep-current"}],
        }),
    ]

    def fake_urlopen(req, timeout=None):
        seen.append((req.full_url, req.get_method(), timeout))
        return responses.pop(0)

    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", fake_urlopen):
        resp = client.chat("请打开设置", timeout_sec=30)

    assert resp.response == "done"
    assert resp.history == history
    assert resp.episode_id == "ep-current"
    assert seen[0][0].endswith("/api/chat")
    assert seen[1][0].endswith("/api/chat/result?request_id=req-1&wait=true")
    assert seen[1][2] == 30


@pytest.mark.parametrize("messages, expected", [
    ([{"episode_id": "ep-current"}], "ep-current"),
    ([{"episode_id": "ep-current"}, {"episode_id": "ep-other"}], None),
    ([], None),
])
def test_chat_correlation_prefers_current_request_over_old_history(messages, expected):
    client = AgentClient(base_url="http://test")
    body = {
        "status": "complete", "response": "done", "messages": messages,
        "history": [{"episode_id": "ep-previous"}],
    }
    with patch("urllib.request.urlopen", _captured({}, body=body)):
        response = client._wait_for_chat_result("req-1")
    assert response.episode_id == expected


def test_chat_error_retains_execution_correlation():
    client = AgentClient(base_url="http://test")
    body = {
        "status": "error", "error": "provider failed",
        "messages": [{"episode_id": "ep-failed"}],
    }
    with patch("urllib.request.urlopen", _captured({}, body=body)), \
         pytest.raises(AgentRequestError) as exc_info:
        client._wait_for_chat_result("req-failed")
    assert exc_info.value.request_id == "req-failed"
    assert exc_info.value.episode_id == "ep-failed"


def test_chat_episode_id_reads_in_progress_request_without_waiting():
    client = AgentClient(base_url="http://test")
    seen = {}
    body = {"status": "running", "messages": [{"episode_id": "ep-running"}]}
    with patch("urllib.request.urlopen", _captured(seen, body=body)):
        assert client.chat_episode_id("req/one") == "ep-running"
    assert seen["url"].endswith("/api/chat/result?request_id=req%2Fone")
    assert seen["timeout"] == 5


def test_get_history_returns_current_history():
    history = [{"type": "tool_call", "tool_name": "screenshot"}]
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", _captured(seen, body=history)):
        result = client.get_history()
    assert seen["method"] == "GET"
    assert seen["url"].endswith("/api/history")
    assert result == history


def test_get_episode_uses_episode_id_in_path_and_unwraps_episode():
    seen = {}
    episode_id = "ep_1786723200000000000_0123abcd"
    episode = {
        "id": episode_id,
        "retrieved_memory_refs": ["personamem_music_expression"],
    }
    client = AgentClient(base_url="http://test")

    with patch(
        "urllib.request.urlopen",
        _captured(seen, body={"episode": episode}),
    ):
        result = client.get_episode(episode_id)

    assert seen["method"] == "GET"
    assert seen["url"].endswith(f"/api/episodes/{episode_id}")
    assert result == episode


def test_device_type_reads_runtime_phone_bridge_status():
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch(
        "urllib.request.urlopen",
        _captured(seen, body={"device_type": "Android"}),
    ):
        result = client.device_type()

    assert seen["method"] == "GET"
    assert seen["url"].endswith("/api/phone-bridge/status")
    assert result == "Android"


def test_chat_body_carries_only_fields_the_agent_accepts():
    """The daemon's ChatRequest has no skills field and drops unknown JSON, so
    sending one would be a silent no-op rather than a preload."""
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen",
               _captured(seen, body={"response": "ok", "history": []})):
        client.chat("请打开设置")
    body = json.loads(seen["body"])
    assert "skills" not in body
    assert set(body) == {"message", "request_id"}


def test_chat_non_200_error_preserves_request_id():
    seen = {}
    client = AgentClient(base_url="http://test")

    with patch("urllib.request.urlopen", _captured(seen, status=503)), \
         pytest.raises(AgentRequestError) as exc_info:
        client.chat("prepare device")

    request_id = json.loads(seen["body"])["request_id"]
    assert request_id.startswith("benchmark-")
    assert exc_info.value.request_id == request_id


@pytest.mark.parametrize(
    ("method_name", "transport_name", "expected_message"),
    [
        ("cancel_chat", "_post", "chat/cancel returned invalid JSON"),
        ("chat_result_status", "_get", "chat/result returned invalid JSON"),
    ],
)
def test_chat_recovery_rejects_invalid_json(
    method_name, transport_name, expected_message
):
    client = AgentClient(base_url="http://test")

    with patch.object(client, transport_name, return_value=(200, b"not-json")), \
         pytest.raises(AgentRequestError) as exc_info:
        getattr(client, method_name)("req-1")

    assert expected_message in str(exc_info.value)
    assert exc_info.value.request_id == "req-1"


def test_recover_after_timeout_waits_until_clear_succeeds(monkeypatch):
    sleeps = []
    monkeypatch.setattr(time, "sleep", lambda seconds: sleeps.append(seconds))

    class RecoverClient:
        def __init__(self):
            self.attempts = 0

        def health(self) -> bool:
            return True

        def clear_history(self, timeout: int = 30) -> None:
            self.attempts += 1
            if self.attempts < 2:
                raise AgentTimeoutError("busy")

    client = RecoverClient()
    assert AgentClient.recover_after_timeout(client, timeout_sec=10, poll_sec=1) is True
    assert client.attempts == 2
    assert sleeps == [1]


def test_recover_after_timeout_cancels_timed_out_chat_before_clear(monkeypatch):
    seen = []
    responses = [
        FakeResponse(200, {"request_id": "req-1"}),
        socket.timeout("read timed out"),
        FakeResponse(200, {"request_id": "req-1", "status": "canceled"}),
        FakeResponse(200, {"status": "running"}),
        FakeResponse(200, {"status": "error", "error": "request canceled"}),
        FakeResponse(200, {"status": "ok"}),
    ]

    def fake_urlopen(req, timeout=None):
        seen.append((req.full_url, req.get_method(), timeout))
        response = responses.pop(0)
        if isinstance(response, BaseException):
            raise response
        return response

    monkeypatch.setattr(time, "sleep", lambda _seconds: None)
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", fake_urlopen):
        with pytest.raises(AgentTimeoutError) as exc_info:
            client.chat("prepare device", timeout_sec=1)

        assert exc_info.value.request_id == "req-1"
        assert client.recover_after_timeout(timeout_sec=10, poll_sec=1) is True

    assert [entry[1] for entry in seen] == ["POST", "GET", "POST", "GET", "GET", "POST"]
    assert seen[2][0].endswith("/api/chat/cancel")
    assert seen[3][0].endswith("/api/chat/result?request_id=req-1")
    assert seen[4][0].endswith("/api/chat/result?request_id=req-1")
    assert seen[5][0].endswith("/api/clear")


def test_chat_timeout_raises():
    def fake_urlopen(req, timeout=None):
        raise socket.timeout("read timed out")
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", fake_urlopen), \
         pytest.raises(AgentTimeoutError):
        client.chat("hi", timeout_sec=1)


def test_invoke_tool_returns_output():
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen",
               _captured(seen, body={"output": "{}", "is_error": False, "duration_ms": 12})):
        out = client.invoke_tool("keyboard_tap", {"keys": ["escape"]})
    assert seen["url"].endswith("/api/tools/keyboard_tap")
    assert "escape" in seen["body"]
    assert seen["timeout"] == 90
    assert out.is_error is False
    assert out.duration_ms == 12


def test_invoke_tool_can_send_benchmark_task_id_header():
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen",
               _captured(seen, body={"output": "{}", "is_error": False, "duration_ms": 12})):
        client.invoke_tool("screenshot", {}, benchmark_task_id="suite.json:t1")

    assert seen["headers"]["benchmark-task-id"] == "suite.json:t1"


def test_seed_memory_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="seed-token")
    with patch("urllib.request.urlopen", _captured(seen, body={"status": "seeded", "id": "mem-1"})):
        result = client.seed_memory({"id": "mem-1", "content": "remember this"})

    assert seen["url"].endswith("/api/benchmark/seed_memory")
    assert seen["headers"]["authorization"] == "Bearer seed-token"
    assert result == {"status": "seeded", "id": "mem-1"}


def test_seed_episode_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="episode-token")
    episode = {"id": "ep-1", "user_goal": "verify a device procedure"}
    with patch("urllib.request.urlopen", _captured(seen, body={"status": "seeded", "id": "ep-1"})):
        result = client.seed_episode(episode)

    assert seen["url"].endswith("/api/benchmark/seed_episode")
    assert seen["headers"]["authorization"] == "Bearer episode-token"
    assert json.loads(seen["body"]) == episode
    assert result == {"status": "seeded", "id": "ep-1"}


def test_seed_session_chunk_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="chunk-token")
    chunk = {
        "session_id": "s-1",
        "summary": "old conversation",
        "messages": [{"role": "user", "content": "remember this"}],
    }
    with patch("urllib.request.urlopen", _captured(seen, body={"status": "seeded", "session_id": "s-1"})):
        result = client.seed_session_chunk(chunk, timeout=45)

    assert seen["url"].endswith("/api/benchmark/seed_session_chunk")
    assert seen["headers"]["authorization"] == "Bearer chunk-token"
    assert json.loads(seen["body"]) == chunk
    assert seen["timeout"] == 45
    assert result == {"status": "seeded", "session_id": "s-1"}


def test_process_episode_memory_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="episode-token")
    response = {"episode_id": "ep-1", "status": "done", "memory_ids": ["devmem-1"]}
    with patch("urllib.request.urlopen", _captured(seen, body=response)):
        result = client.process_episode_memory("ep-1", timeout=90)

    assert seen["url"].endswith("/api/benchmark/episode-memory/process")
    assert seen["headers"]["authorization"] == "Bearer episode-token"
    assert json.loads(seen["body"]) == {"episode_id": "ep-1"}
    assert seen["timeout"] == 90
    assert result == response


def test_seed_notification_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="notification-token")
    events = [{"title": "Package", "message": "Tomorrow"}]
    with patch(
        "urllib.request.urlopen",
        _captured(seen, body={"status": "seeded", "context_ids": ["1"]}),
    ):
        result = client.seed_notification(events)

    assert seen["url"].endswith("/api/benchmark/seed_notification")
    assert seen["headers"]["authorization"] == "Bearer notification-token"
    assert '"events"' in seen["body"]
    assert result == {"status": "seeded", "context_ids": ["1"]}


def test_process_notification_memory_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="notification-token")
    with patch(
        "urllib.request.urlopen",
        _captured(seen, body={"memory_cursor": "1", "memory_ids": ["tmp_notification_1"]}),
    ):
        result = client.process_notification_memory()

    assert seen["url"].endswith("/api/benchmark/notification-memory/process")
    assert seen["headers"]["authorization"] == "Bearer notification-token"
    assert result["memory_cursor"] == "1"


def test_http_422_raises_structured_semantic_error():
    class SemanticHTTPErrorResponse:
        def read(self):
            return b"invalid proposal"

        def close(self):
            pass

    def fail_urlopen(*args, **kwargs):
        import urllib.error

        raise urllib.error.HTTPError(
            "http://test/api/benchmark/notification-memory/process",
            422,
            "Unprocessable Entity",
            {},
            SemanticHTTPErrorResponse(),
        )

    client = AgentClient(base_url="http://test", benchmark_token="token")
    with patch("urllib.request.urlopen", fail_urlopen), pytest.raises(
        AgentSemanticError
    ) as exc_info:
        client.process_notification_memory()

    assert exc_info.value.status_code == 422


def test_set_phone_bridge_state_sends_benchmark_token_header():
    seen = {}
    client = AgentClient(base_url="http://test", benchmark_token="state-token")
    state = {
        "platform": "ios",
        "app_state": "background",
        "pip_bridge_enabled": True,
    }
    with patch(
        "urllib.request.urlopen",
        _captured(seen, body={"ok": True, "status": state}),
    ):
        result = client.set_phone_bridge_state(state)

    assert seen["url"].endswith("/api/benchmark/phone_bridge_state")
    assert seen["headers"]["authorization"] == "Bearer state-token"
    assert json.loads(seen["body"])["pip_bridge_enabled"] is True
    assert result["ok"] is True


def test_health_returns_true_when_tools_endpoint_ok():
    seen = {}
    client = AgentClient(base_url="http://test")
    with patch("urllib.request.urlopen", _captured(seen, body={"tools": []})):
        assert client.health() is True
    assert seen["url"].endswith("/api/tools")
    assert seen["method"] == "GET"


def test_worker_chat_posts_to_benchmark_worker_endpoint_and_waits():
    calls = []

    def fake_urlopen(req, timeout=None):
        calls.append({
            "url": req.full_url,
            "method": req.get_method(),
            "headers": {k.lower(): v for k, v in req.header_items()},
            "body": req.data.decode("utf-8") if req.data else None,
        })
        if req.full_url.endswith("/api/benchmark/worker_chat"):
            payload = {"request_id": "worker-req-1"}
        else:
            payload = {
                "status": "complete",
                "response": "<final_answer>(b)</final_answer>",
                "history": [{"type": "assistant", "content": "<final_answer>(b)</final_answer>", "episode_id": "ep-w1"}],
            }

        class FakeResp:
            status = 200
            def read(self): return json.dumps(payload).encode("utf-8")
            def __enter__(self): return self
            def __exit__(self, *a): return False

        return FakeResp()

    client = AgentClient(base_url="http://test", benchmark_token="bench-tok")
    with patch("urllib.request.urlopen", fake_urlopen):
        resp = client.worker_chat("Choose option")

    assert calls[0]["url"] == "http://test/api/benchmark/worker_chat"
    assert calls[0]["headers"]["authorization"] == "Bearer bench-tok"
    assert "/api/chat/result?request_id=worker-req-1&wait=true" in calls[1]["url"]
    assert resp.response == "<final_answer>(b)</final_answer>"
    assert resp.episode_id == "ep-w1"


def test_wait_for_agent_tasks_settles_on_terminal_and_pending_user_action():
    responses = iter([
        {"task": {"id": "t1", "status": "running"}, "timeline": {"steps": []}},
        {"task": {"id": "t2", "status": "queued"}, "timeline": {"steps": []}},
        {"task": {"id": "t1", "status": "completed", "result": "Opened Settings"}, "timeline": {"steps": []}},
        {
            "task": {
                "id": "t2",
                "status": "running",
                "pending_user_action": {"action_id": "a1", "reason": "Unlock phone", "details": "Enter PIN"},
            },
            "timeline": {"steps": []},
        },
    ])

    def fake_get_agent_task(task_id, timeout=5):
        return next(responses)

    client = AgentClient(base_url="http://test")
    client.get_agent_task = fake_get_agent_task
    details = client.wait_for_agent_tasks(["t1", "t2"], timeout_sec=5, poll_sec=0.01)

    assert [d["task"]["id"] for d in details] == ["t1", "t2"]
    assert details[0]["task"]["status"] == "completed"
    assert details[1]["task"]["pending_user_action"]["reason"] == "Unlock phone"


def test_wait_for_agent_tasks_timeout_cancels_and_recovers():
    cancelled = []
    status_calls = {"count": 0}
    cleared = []

    client = AgentClient(base_url="http://test")
    client.get_agent_task = lambda tid, timeout=5: (
        {"task": {"id": tid, "status": "cancelled"}, "timeline": {"steps": []}}
        if status_calls["count"] > 0 and cancelled
        else {"task": {"id": tid, "status": "running"}, "timeline": {"steps": []}}
    )

    def fake_cancel(tid, timeout=10):
        cancelled.append(tid)
        status_calls["count"] += 1
        return {"id": tid, "status": "cancelling"}

    client.cancel_agent_task = fake_cancel
    client.clear_history = lambda timeout=15: cleared.append(timeout)

    with pytest.raises(AgentTimeoutError) as exc_info:
        client.wait_for_agent_tasks(["task-stuck"], timeout_sec=0.02, poll_sec=0.01)

    assert exc_info.value.task_ids == ["task-stuck"]
    assert cancelled == ["task-stuck"]
    assert "task-stuck" in client._pending_agent_task_ids
    assert client.recover_after_timeout(timeout_sec=5, poll_sec=0.01) is True
    assert "task-stuck" not in client._pending_agent_task_ids
    assert len(cleared) == 1


def test_fetch_task_episodes_waits_for_settled_episode():
    list_calls = {"n": 0}
    client = AgentClient(base_url="http://test")

    def fake_list(*, task_id=None, limit=20, timeout=5):
        list_calls["n"] += 1
        assert task_id == "task-1"
        if list_calls["n"] == 1:
            return [{"id": "ep-1", "task_id": "task-1", "status": "running"}]
        return [{"id": "ep-1", "task_id": "task-1", "status": "completed"}]

    client.list_episodes = fake_list
    client.get_episode = lambda ep_id: {"id": ep_id, "task_id": "task-1", "events": []}

    episodes = client.fetch_task_episodes("task-1", wait_sec=2.0, poll_sec=0.01)
    assert list_calls["n"] == 2
    assert [ep["id"] for ep in episodes] == ["ep-1"]


def test_wait_for_agent_tasks_retries_transient_read_errors_and_enforces_deadline(monkeypatch):
    import runner.agent_client as ac

    now = {"t": 0.0}
    monkeypatch.setattr(ac.time, "monotonic", lambda: now["t"])
    monkeypatch.setattr(ac.time, "sleep", lambda dt: now.__setitem__("t", now["t"] + dt))

    # Case 1: transient timeout + connection error succeed within deadline.
    calls = {"n": 0}
    seen_timeouts: list[float] = []

    def fake_get_retry(tid, timeout=5.0):
        calls["n"] += 1
        seen_timeouts.append(timeout)
        now["t"] += 0.5
        if calls["n"] == 1:
            raise AgentTimeoutError("read timed out")
        if calls["n"] == 2:
            raise AgentRequestError("connection reset")
        return {"task": {"id": tid, "status": "completed", "result": "ok"}}

    client = AgentClient(base_url="http://test")
    client.get_agent_task = fake_get_retry
    details = client.wait_for_agent_tasks(["t-retry"], timeout_sec=5.0, poll_sec=0.1)
    assert details[0]["task"]["status"] == "completed"
    assert calls["n"] == 3
    assert all(t <= 5.0 for t in seen_timeouts)

    # Case 2: final read caps timeout to remaining budget and rejects completion after deadline.
    now["t"] = 0.0
    late_timeouts: list[float] = []
    cancelled: list[str] = []

    def fake_get_late(tid, timeout=5.0):
        late_timeouts.append(timeout)
        now["t"] += 0.4  # exceeds 0.1s budget
        return {"task": {"id": tid, "status": "completed", "result": "too late"}}

    client2 = AgentClient(base_url="http://test")
    client2.get_agent_task = fake_get_late
    client2.cancel_agent_task = lambda tid, timeout=10: (cancelled.append(tid), {})[1]
    with pytest.raises(AgentTimeoutError) as exc_info:
        client2.wait_for_agent_tasks(["t-late"], timeout_sec=0.1, poll_sec=0.05)
    assert late_timeouts == [pytest.approx(0.1)]
    assert exc_info.value.task_snapshots[0]["task"]["id"] == "t-late"

    # Case 3: retryable 500 on task A must still poll completed task B and not cancel B.
    now["t"] = 0.0
    cancelled_ab: list[str] = []

    def fake_get_ab(tid, timeout=5.0):
        now["t"] += 0.2
        if tid == "task-a":
            raise AgentRequestError("HTTP 500", status_code=500)
        return {"task": {"id": "task-b", "status": "completed", "result": "B done"}}

    client3 = AgentClient(base_url="http://test")
    client3.get_agent_task = fake_get_ab
    client3.cancel_agent_task = lambda tid, timeout=10: (cancelled_ab.append(tid), {})[1]
    with pytest.raises(AgentTimeoutError) as exc_ab:
        client3.wait_for_agent_tasks(["task-a", "task-b"], timeout_sec=0.5, poll_sec=0.05)
    assert [s["task"]["id"] for s in exc_ab.value.task_snapshots] == ["task-b"]
    assert cancelled_ab == ["task-a"]


def test_recover_after_timeout_requires_terminal_status_not_pending_user_action():
    polls = iter([
        {
            "task": {
                "id": "task-paused",
                "status": "cancelling",
                "pending_user_action": {"reason": "Unlock phone"},
            }
        },
        {"task": {"id": "task-paused", "status": "cancelled"}},
    ])
    cancelled: list[str] = []
    cleared: list[int] = []
    poll_count = {"n": 0}

    client = AgentClient(base_url="http://test")
    client._pending_agent_task_ids.add("task-paused")
    client.cancel_agent_task = lambda tid, timeout=10: (cancelled.append(tid), {})[1]

    def fake_get(tid, timeout=5):
        poll_count["n"] += 1
        return next(polls)

    client.get_agent_task = fake_get
    client.clear_history = lambda timeout=15: cleared.append(timeout)

    assert client.recover_after_timeout(timeout_sec=5, poll_sec=0.01) is True
    assert poll_count["n"] == 2
    assert cancelled == ["task-paused"]
    assert "task-paused" not in client._pending_agent_task_ids
    assert len(cleared) == 1


def test_fetch_task_episodes_paginates_all_pages_and_flags_incomplete_fetches():
    client = AgentClient(base_url="http://test")
    requests: list[str] = []

    def fake_get(path, timeout=5):
        requests.append(path)
        if "offset=50" in path:
            body = {"episodes": [{"id": "ep-51", "task_id": "t-many", "status": "active"}], "has_more": False}
        else:
            eps = [{"id": f"ep-{i}", "task_id": "t-many", "status": "active"} for i in range(1, 51)]
            body = {"episodes": eps, "has_more": True}
        return 200, json.dumps(body).encode("utf-8")

    client._get = fake_get
    client.get_episode = lambda ep_id: {"id": ep_id, "task_id": "t-many", "events": []}

    episodes = client.fetch_task_episodes("t-many", wait_sec=1.0, poll_sec=0.01)
    assert len(episodes) == 51
    assert episodes[-1]["id"] == "ep-51"
    assert "t-many" not in client._incomplete_episode_task_ids
    assert any("offset=50" in p for p in requests)

    # If a single get_episode fails, mark task incomplete instead of silently dropping it.
    def flaky_get_episode(ep_id):
        if ep_id == "ep-51":
            raise AgentRequestError("HTTP 500", status_code=500)
        return {"id": ep_id, "task_id": "t-many", "events": []}

    client.get_episode = flaky_get_episode
    partial = client.fetch_task_episodes("t-many", wait_sec=0.02, poll_sec=0.01)
    assert len(partial) == 50
    assert "t-many" in client._incomplete_episode_task_ids

    # Partial page 1 must be preserved when a later retry fails on page 1, and running details mark incomplete.
    calls = {"n": 0}
    client2 = AgentClient(base_url="http://test")

    def fake_get_partial(path, timeout=5):
        calls["n"] += 1
        if calls["n"] == 1:
            return 200, json.dumps({"episodes": [{"id": "ep-p1", "task_id": "t-partial", "status": "active"}], "has_more": True}).encode()
        raise AgentTimeoutError("page timeout")

    client2._get = fake_get_partial
    client2.get_episode = lambda ep_id: {"id": ep_id, "task_id": "t-partial", "status": "running", "events": []}
    retained = client2.fetch_task_episodes("t-partial", wait_sec=0.06, poll_sec=0.02)
    assert [e["id"] for e in retained] == ["ep-p1"]
    assert "t-partial" in client2._incomplete_episode_task_ids

    # Shorter partial retry must retain entries collected on an earlier sweep.
    sweep_calls = {"n": 0}
    client3 = AgentClient(base_url="http://test")

    def fake_get_shorter_retry(path, timeout=5):
        sweep_calls["n"] += 1
        if sweep_calls["n"] == 1:
            return 200, json.dumps({"episodes": [{"id": "ep-1", "task_id": "t-retry", "status": "active"}], "has_more": True}).encode()
        if sweep_calls["n"] == 2:
            return 200, json.dumps({"episodes": [{"id": "ep-2", "task_id": "t-retry", "status": "active"}], "has_more": True}).encode()
        if sweep_calls["n"] == 3:
            raise AgentTimeoutError("page 3 timeout")
        if sweep_calls["n"] == 4:
            return 200, json.dumps({"episodes": [{"id": "ep-1", "task_id": "t-retry", "status": "active"}], "has_more": True}).encode()
        raise AgentTimeoutError("page 2 timeout")

    client3._get = fake_get_shorter_retry
    client3.get_episode = lambda ep_id: {"id": ep_id, "task_id": "t-retry", "status": "active", "events": []}
    retained_multi = client3.fetch_task_episodes("t-retry", wait_sec=0.06, poll_sec=0.02)
    assert [e["id"] for e in retained_multi] == ["ep-1", "ep-2"]
    assert "t-retry" in client3._incomplete_episode_task_ids

    # Unrelated episodes (e.g. older daemon ignoring ?task_id=) must be rejected and marked incomplete.
    client4 = AgentClient(base_url="http://test")
    client4._get = lambda path, timeout=5: (
        200,
        json.dumps({"episodes": [{"id": "ep-other", "status": "active"}, {"id": "ep-match", "status": "active"}]}).encode(),
    )
    client4.get_episode = lambda ep_id: (
        {"id": ep_id, "task_id": "t-want", "status": "active", "events": []}
        if ep_id == "ep-match"
        else {"id": ep_id, "task_id": "t-other", "status": "active", "events": []}
    )
    filtered = client4.fetch_task_episodes("t-want", wait_sec=0.02, poll_sec=0.01)
    assert [e["id"] for e in filtered] == ["ep-match"]
    assert "t-want" in client4._incomplete_episode_task_ids


def test_submit_worker_chat_tracks_request_id_on_incomplete_read(monkeypatch):
    import http.client
    import urllib.request

    class TruncatedResponse:
        status = 200
        def __enter__(self): return self
        def __exit__(self, *args): return False
        def read(self): raise http.client.IncompleteRead(b'{"request_id":')

    monkeypatch.setattr(urllib.request, "urlopen", lambda req, timeout=None: TruncatedResponse())
    client = AgentClient(base_url="http://test", benchmark_token="tok")
    with pytest.raises(AgentRequestError) as exc_info:
        client.submit_worker_chat("quiz", timeout_sec=5)
    assert exc_info.value.request_id
    assert exc_info.value.request_id in client._pending_chat_request_ids


@pytest.mark.parametrize("name", ["résumé.pdf", 'report "final".pdf'])
def test_upload_shared_file_sends_a_parseable_filename(name):
    from email.parser import BytesParser
    from email.policy import HTTP

    seen = {}

    def urlopen(req, timeout=None):
        seen["raw"] = f"Content-Type: {req.get_header('Content-type')}\r\n\r\n".encode() + req.data
        response = MagicMock(status=201)
        response.read.return_value = json.dumps({"name": name}).encode()
        response.__enter__.return_value = response
        return response

    with patch("urllib.request.urlopen", urlopen):
        AgentClient(base_url="http://test").upload_shared_file(name, b"%PDF-1.4\r\n")

    (part,) = BytesParser(policy=HTTP).parsebytes(seen["raw"]).iter_parts()
    assert part.get_filename() == name
    assert part.get_payload(decode=True) == b"%PDF-1.4\r\n"
