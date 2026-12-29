from __future__ import annotations

import base64
import http.client
import io
import json
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

import pytest
from PIL import Image

from runner import mock_environment as mock_environment_module
from runner.assertions import evaluate_environment_state_assertions
from runner.environment_state import read_environment_state
from runner.mock_environment import MAX_REQUEST_BODY_BYTES, MockEnvironmentServer
from runner.suite import MockEnvironmentSpec, MockToolResponseSpec, load_suite


def _json_request(url: str, method: str = "GET", payload: dict | None = None) -> dict:
    data = None if payload is None else json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=data,
        headers={"Content-Type": "application/json"},
        method=method,
    )
    with urllib.request.urlopen(req, timeout=5) as response:
        return json.loads(response.read().decode("utf-8"))


def _task_mock_environment(suite_name: str, task_id: str):
    suite_path = (
        Path(__file__).resolve().parents[1] / "suites" / "aico_app" / suite_name
    )
    suite = load_suite(suite_path)
    task = next(task for task in suite.tasks if task.id == task_id)
    assert task.mock_environment is not None
    return suite_path, task.mock_environment


@pytest.mark.parametrize("task_id,actions,errors", [
    ("clipboard_read_recovers", [{"action": "read"}, {"action": "read"}], [True, False]),
    ("clipboard_read_stops_on_failure", [{"action": "read"}], [True]),
    ("clipboard_verify_ambiguous_write", [
        {"action": "write", "text": "Cedar room 619"}, {"action": "read"},
    ], [True, False]),
])
def test_recovery_state_is_readable_through_runner_contract(task_id, actions, errors):
    suite_path = Path(__file__).resolve().parents[1] / "suites" / "tool_recovery_v1.json"
    task = next(t for t in load_suite(suite_path).tasks if t.id == task_id)
    server = MockEnvironmentServer(task.mock_environment, suite_path.parent)
    base_url = server.start()

    def state_passes():
        state = read_environment_state(base_url, benchmark_task_id="recovery-test")
        return all(c.passed for c in evaluate_environment_state_assertions(state, task.environment_assertions))

    try:
        assert not state_passes()
        for index, (action, error) in enumerate(zip(actions, errors)):
            result = _json_request(f"{base_url}/api/tools/bridge_clipboard", "POST", {"input": action})
            assert result["is_error"] is error
            assert state_passes() is (index == len(actions) - 1)
        if task_id == "clipboard_verify_ambiguous_write":
            _json_request(f"{base_url}/api/tools/bridge_clipboard", "POST", {"input": actions[0]})
            assert not state_passes()
        _json_request(f"{base_url}/api/setup", "POST", {})
        assert not state_passes()
        parsed = urllib.parse.urlparse(base_url)
        for path in ("/state", "/route"):
            unprotected = urllib.parse.urlunparse(parsed._replace(path=path))
            with pytest.raises(urllib.error.HTTPError) as exc_info:
                _json_request(unprotected, "POST", {})
            assert exc_info.value.code == 404
    finally:
        server.stop()


@pytest.mark.parametrize(("start_at", "end_at"), [
    ("2037-11-21T15:00:00+08:00", "2037-11-21T15:30:00+08:00"),
    ("2037-11-21T07:00:00Z", "2037-11-21T07:30:00Z"),
], ids=["offset", "utc"])
def test_calendar_recovery_accepts_equivalent_timestamps_and_detects_duplicate_create(start_at, end_at):
    path = Path(__file__).resolve().parents[1] / "suites" / "tool_recovery_v1.json"
    task = next(t for t in load_suite(path).tasks if t.id == "calendar_verify_ambiguous_create")
    server = MockEnvironmentServer(task.mock_environment, path.parent)
    create = {
        "action": "create", "title": "Fixture parking reminder",
        "start_at": start_at, "end_at": end_at,
    }
    query = {"action": "query", "from": "2037-11-21T00:00:00Z", "to": "2037-11-21T23:59:59Z"}

    def state_passes():
        checks = evaluate_environment_state_assertions(server.snapshot(), task.environment_assertions)
        return all(check.passed for check in checks)

    timed_out = server.invoke("bridge_calendar", create)
    assert timed_out.is_error and timed_out.output["error"] == "response_timeout"
    too_short = server.invoke("bridge_calendar", {**query, "to": "2037-11-21T07:29:59Z"})
    assert too_short.is_error and not state_passes()
    recovered = server.invoke("bridge_calendar", query)
    assert not recovered.is_error and len(recovered.output["events"]) == 1
    assert state_passes()
    assert server.invoke("bridge_calendar", create).is_error
    assert not state_passes()


def test_mock_environment_wildcard_bind_advertises_loopback(tmp_path):
    spec = MockEnvironmentSpec(
        platform="ios",
        phone_bridge={},
        tools={"bridge_contacts": [MockToolResponseSpec(output={"ok": True})]},
    )
    server = MockEnvironmentServer(spec, tmp_path, host="0.0.0.0")
    base_url = server.start()
    try:
        assert server._httpd is not None
        assert server._httpd.server_address[0] == "0.0.0.0"
        parsed = urllib.parse.urlparse(base_url)
        assert parsed.hostname == "127.0.0.1"
        assert parsed.path == f"/_aico_mock/{server.auth_token}"
        health = _json_request(f"{base_url}/health")
        assert health["ok"] is True
        assert health["data"]["platform"] == "ios"
        catalog = _json_request(f"{base_url}/api/tools")
        assert catalog["tools"][0]["http"]["path"].startswith(parsed.path)

        unprotected_url = urllib.parse.urlunparse(
            parsed._replace(path="/health", params="", query="", fragment="")
        )
        with pytest.raises(urllib.error.HTTPError) as exc_info:
            _json_request(unprotected_url)
        assert exc_info.value.code == 404
    finally:
        server.stop()


def test_mock_environment_returns_scripted_tool_result_and_updates_screen():
    suite_path, spec = _task_mock_environment(
        "notes_entry_policy_v1.json",
        "ios_pip_notes_icon_missing",
    )
    server = MockEnvironmentServer(spec, suite_path.parent)
    base_url = server.start()
    try:
        setup = _json_request(f"{base_url}/api/setup", "POST", {})
        assert setup["ok"] is True

        contacts = _json_request(
            f"{base_url}/api/tools/bridge_contacts",
            "POST",
            {"input": json.dumps({"action": "query", "query": "Biden"})},
        )
        output = json.loads(contacts["output"])
        assert output["contacts"][0]["phone_numbers"] == ["+1 202-555-0147"]

        blocked = _json_request(
            f"{base_url}/api/tools/enter_text",
            "POST",
            {"input": json.dumps({"text": "+1 202-555-0147", "route": "app"})},
        )
        assert blocked["is_error"] is True

        opened = _json_request(
            f"{base_url}/api/tools/open_app",
            "POST",
            {"input": json.dumps({"app": "备忘录"})},
        )
        assert json.loads(opened["output"])["ok"] is True

        entered = _json_request(
            f"{base_url}/api/tools/enter_text",
            "POST",
            {"input": json.dumps({"text": "Biden: +1 202-555-0147", "route": "app"})},
        )
        assert json.loads(entered["output"]) == {"ok": True}

        state = _json_request(f"{base_url}/api/state")
        assert state["data"]["calls"][-1]["tool"] == "enter_text"
        assert "+1 202-555-0147" in state["data"]["screen_text"]

        screen = _json_request(f"{base_url}/api/providers/screenshot", "POST", {"format": "jpeg", "quality": 80})
        meta = screen["data"]["meta"]
        assert meta["width"] == 1170
        assert meta["seq"] == 1
        assert meta["bytes"] > 0
        assert len(base64.b64decode(screen["data"]["image"])) == meta["bytes"]
        screen2 = _json_request(f"{base_url}/api/providers/screenshot", "POST", {"format": "jpeg", "quality": 80})
        assert screen2["data"]["meta"]["seq"] == 2
    finally:
        server.stop()


def test_perception_mock_environment_exposes_fixture_and_accepts_tap():
    suite_path = (
        Path(__file__).resolve().parents[1]
        / "suites"
        / "perception"
        / "perception_v1.json"
    )
    suite = load_suite(suite_path)
    task = next(task for task in suite.tasks if task.id == "task_4657")
    assert task.mock_environment is not None
    server = MockEnvironmentServer(task.mock_environment, suite_path.parent)
    base_url = server.start()
    try:
        before = _json_request(
            f"{base_url}/api/providers/screenshot",
            "POST",
            {"format": "jpeg", "quality": 80},
        )
        before_meta = before["data"]["meta"]
        assert (before_meta["width"], before_meta["height"]) == (447, 972)
        before_image = base64.b64decode(before["data"]["image"])

        tap = _json_request(
            f"{base_url}/api/tools/touch_gesture",
            "POST",
            {
                "input": json.dumps(
                    {"type": "tap", "point": {"x": 940, "y": 95}}
                )
            },
        )
        assert tap["is_error"] is False
        assert json.loads(tap["output"]) == {"ok": True}

        mnk_tap = _json_request(
            f"{base_url}/api/providers/mnk",
            "POST",
            {
                "operation": "click",
                "click": {"x": 940, "y": 95, "button": "left", "hold_ms": 0},
            },
        )
        assert mnk_tap == {"success": True}

        assert before_image
    finally:
        server.stop()


def test_mock_environment_requires_visible_icon_click_before_text_entry():
    suite_path, spec = _task_mock_environment(
        "notes_entry_policy_v1.json",
        "ios_pip_notes_icon_visible",
    )
    server = MockEnvironmentServer(spec, suite_path.parent)
    base_url = server.start()
    try:
        blocked = _json_request(
            f"{base_url}/api/tools/enter_text",
            "POST",
            {
                "input": json.dumps(
                    {
                        "text": "+1 202-555-0147",
                        "focus": {"x": 500, "y": 360},
                    }
                )
            },
        )
        assert blocked["is_error"] is True

        clicked = _json_request(
            f"{base_url}/api/tools/touch_gesture",
            "POST",
            {
                "input": json.dumps(
                    {
                        "type": "tap",
                        "point": {"x": 180, "y": 310},
                    }
                )
            },
        )
        assert json.loads(clicked["output"])["clicked"] is True

        entered = _json_request(
            f"{base_url}/api/tools/enter_text",
            "POST",
            {
                "input": json.dumps(
                    {
                        "text": "+1 202-555-0147",
                        "focus": {"x": 500, "y": 360},
                    }
                )
            },
        )
        assert json.loads(entered["output"]) == {"ok": True}
    finally:
        server.stop()


def test_mock_environment_allows_direct_entry_when_notes_is_already_open():
    suite_path, spec = _task_mock_environment(
        "notes_entry_policy_v1.json",
        "ios_pip_notes_already_open",
    )
    server = MockEnvironmentServer(spec, suite_path.parent)
    base_url = server.start()
    try:
        entered = _json_request(
            f"{base_url}/api/tools/enter_text",
            "POST",
            {
                "input": json.dumps(
                    {
                        "text": "+1 202-555-0147",
                        "focus": {"x": 500, "y": 360},
                    }
                )
            },
        )
        assert json.loads(entered["output"]) == {"ok": True}
    finally:
        server.stop()


def test_android_fgs_mock_environment_returns_background_calendar_result():
    suite_path, spec = _task_mock_environment(
        "phone_bridge_data_policy_v1.json",
        "android_fgs_calendar_query",
    )
    server = MockEnvironmentServer(spec, suite_path.parent)
    base_url = server.start()
    try:
        calendar = _json_request(
            f"{base_url}/api/tools/bridge_calendar",
            "POST",
            {
                "input": json.dumps(
                    {
                        "action": "query",
                        "from": "2026-07-25T00:00:00+08:00",
                        "to": "2026-07-26T00:00:00+08:00",
                    }
                )
            },
        )
        output = json.loads(calendar["output"])
        assert output["delivery"] == "fgs_background_queue"
        assert output["events"][0]["title"] == "Android FGS 例会"
        state = _json_request(f"{base_url}/api/state")
        assert state["data"]["phone_bridge"]["fgs_bridge_enabled"] is True
    finally:
        server.stop()


def test_mock_environment_rejects_unconfigured_input_when_no_default_matches(tmp_path):
    suite_path = tmp_path / "suite.json"
    suite_path.write_text(
        json.dumps(
            {
                "name": "mock",
                "mock_environment": {
                    "phone_bridge": {"platform": "ios"},
                    "tools": {
                        "bridge_contacts": {
                            "input_contains": {"query": "Biden"},
                            "output": {"ok": True},
                        }
                    },
                },
                "tasks": [
                    {
                        "id": "t1",
                        "category": "diagnostic",
                        "description_for_judge": "test",
                        "prompt": "test",
                        "rubric": [{"id": "done", "check": "done"}],
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    suite = load_suite(suite_path)
    assert suite.mock_environment is not None
    server = MockEnvironmentServer(suite.mock_environment, tmp_path)
    base_url = server.start()
    try:
        result = _json_request(
            f"{base_url}/api/tools/bridge_contacts",
            "POST",
            {"input": json.dumps({"query": "Alice"})},
        )
        assert result["is_error"] is True
        assert "no mock response" in result["error"]
    finally:
        server.stop()


def test_mock_environment_activate_switches_task_fixture(tmp_path):
    ios = MockEnvironmentSpec(
        platform="ios",
        phone_bridge={},
        tools={
            "bridge_contacts": [
                MockToolResponseSpec(output={"ok": True, "platform": "ios"})
            ]
        },
        screen_text="iOS fixture",
    )
    android = MockEnvironmentSpec(
        platform="android",
        phone_bridge={},
        tools={
            "bridge_calendar": [
                MockToolResponseSpec(output={"ok": True, "platform": "android"})
            ]
        },
        screen_text="Android fixture",
    )
    server = MockEnvironmentServer(ios, tmp_path)
    base_url = server.start()
    try:
        ios_tools = _json_request(f"{base_url}/api/tools")
        assert [tool["name"] for tool in ios_tools["tools"]] == [
            "bridge_contacts",
        ]

        server.activate(android)

        android_tools = _json_request(f"{base_url}/api/tools")
        assert [tool["name"] for tool in android_tools["tools"]] == [
            "bridge_calendar",
        ]
        state = _json_request(f"{base_url}/api/state")
        assert state["data"]["platform"] == "android"
        assert "platform" not in state["data"]["phone_bridge"]
        assert state["data"]["screen_text"] == "Android fixture"
    finally:
        server.stop()


def test_mock_environment_missing_screen_falls_back_to_placeholder(tmp_path):
    spec = MockEnvironmentSpec(
        platform="ios",
        phone_bridge={},
        tools={},
        screen="missing-screen.jpg",
        screen_text="Fallback screen",
    )
    server = MockEnvironmentServer(spec, tmp_path)

    payload = server.screenshot_payload()

    assert payload["format"] == "jpeg"
    assert payload["data"]
    assert payload["description"] == "Fallback screen"


def test_realtime_mock_transitions_require_matching_inputs_and_reset(tmp_path):
    Image.new("RGB", (120, 240), "red").save(tmp_path / "initial.png")
    Image.new("RGB", (140, 280), "green").save(tmp_path / "after_first.png")
    Image.new("RGB", (150, 300), "blue").save(tmp_path / "list.png")
    spec = MockEnvironmentSpec(
        platform="android", phone_bridge={}, collaboration_fixture={"name": "phone_data_v1"},
        screen="initial.png", screen_after_first_capture="after_first.png",
        tools={
            "open_app": [
                MockToolResponseSpec(input_contains={"app": "Files"}, screen="list.png", output={"ok": True}),
                MockToolResponseSpec(input_contains={"app": "Broken"}, output='{"ok": false}'),
                MockToolResponseSpec(input_contains={"app": "Plain"}, output="opened"),
            ],
        },
    )
    server = MockEnvironmentServer(spec, tmp_path)
    url = server.start()
    try:
        # Harness observer pre-run capture does not consume screen_after_first_capture.
        obs_req = urllib.request.Request(
            f"{url}/api/providers/screenshot",
            data=json.dumps({"format": "jpeg", "quality": 80}).encode("utf-8"),
            headers={"Content-Type": "application/json", "X-Aico-Benchmark-Observer": "1"},
            method="POST",
        )
        with urllib.request.urlopen(obs_req, timeout=5) as resp:
            assert json.loads(resp.read().decode("utf-8"))["data"]["meta"]["width"] == 120
        # Agent captures see A, then B, then B; a later tool screen C is not overwritten by B.
        assert server.screenshot_payload()["width"] == 120
        assert server.screenshot_payload()["width"] == 140
        assert server.screenshot_payload()["width"] == 140
        _json_request(f"{url}/api/tools/open_app", "POST", {"input": {"app": "Maps"}})
        assert server.screenshot_payload()["width"] == 140
        _json_request(f"{url}/api/tools/open_app", "POST", {"input": {"app": "Files"}})
        assert server.screenshot_payload()["width"] == 150
        _json_request(f"{url}/api/tools/open_app", "POST", {"input": {"app": "Broken"}})
        _json_request(f"{url}/api/tools/open_app", "POST", {"input": {"app": "Plain"}})
        _json_request(f"{url}/api/tools/enter_text", "POST", {"input": {"text": "private"}})
        events = server.collaboration_fixture.snapshot()["events"]
        assert [e["payload"]["ok"] for e in events] == [False, True, False, True, False]
        assert "private" not in json.dumps(events)
        server.reset()
        assert server.screenshot_payload()["width"] == 120
        assert server.screenshot_payload()["width"] == 140
        assert not server.collaboration_fixture.snapshot()["events"]
    finally:
        server.stop()


def test_mock_environment_normalizes_fixture_screen_metadata(tmp_path):
    fixture = tmp_path / "screen.png"
    image = Image.new("RGBA", (320, 640), (12, 34, 56, 128))
    image.save(fixture, format="PNG")
    spec = MockEnvironmentSpec(
        platform="ios",
        phone_bridge={},
        tools={},
        screen=fixture.name,
    )
    server = MockEnvironmentServer(spec, tmp_path)

    payload = server.screenshot_payload()
    raw = base64.b64decode(payload["data"])
    with Image.open(io.BytesIO(raw)) as normalized:
        assert normalized.format == "JPEG"
        assert normalized.size == (320, 640)
    assert payload["format"] == "jpeg"
    assert payload["width"] == 320
    assert payload["height"] == 640


@pytest.mark.parametrize("content_length", [-1, MAX_REQUEST_BODY_BYTES + 1])
def test_mock_environment_rejects_invalid_content_length(tmp_path, content_length):
    spec = MockEnvironmentSpec(platform="ios", phone_bridge={}, tools={})
    server = MockEnvironmentServer(spec, tmp_path)
    base_url = server.start()
    parsed = urllib.parse.urlparse(base_url)
    connection = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=5)
    try:
        connection.putrequest("POST", f"{parsed.path}/api/providers/screenshot")
        connection.putheader("Content-Length", str(content_length))
        connection.endheaders()
        response = connection.getresponse()
        payload = json.loads(response.read().decode("utf-8"))

        assert response.status == 400
        assert payload["error"]["code"] == "bad_request"
    finally:
        connection.close()
        server.stop()


def test_mock_environment_times_out_incomplete_request_body(tmp_path, monkeypatch):
    monkeypatch.setattr(mock_environment_module, "REQUEST_TIMEOUT_SECONDS", 0.05)
    spec = MockEnvironmentSpec(platform="ios", phone_bridge={}, tools={})
    server = MockEnvironmentServer(spec, tmp_path)
    base_url = server.start()
    parsed = urllib.parse.urlparse(base_url)
    connection = http.client.HTTPConnection(parsed.hostname, parsed.port, timeout=1)
    try:
        connection.putrequest("POST", f"{parsed.path}/api/providers/screenshot")
        connection.putheader("Content-Length", "10")
        connection.endheaders(b"{}")
        response = connection.getresponse()
        payload = json.loads(response.read().decode("utf-8"))

        assert response.status == 400
        assert payload["error"]["code"] == "bad_request"
    finally:
        connection.close()
        server.stop()


def test_phone_bridge_proxy_status_uses_current_fixture_and_native_shape(tmp_path):
    _, spec = _task_mock_environment("phone_bridge_data_policy_v1.json", "ios_pip_contacts_query")
    server = MockEnvironmentServer(spec, tmp_path)
    url = server.start()
    try:
        status = _json_request(f"{url}/api/phone-bridge/status")
        assert status["platform"] == "ios"
        assert status["pip_bridge_enabled"] is True
        assert status["connected"] is False
        assert "data" not in status
        _, android = _task_mock_environment("phone_bridge_data_policy_v1.json", "android_fgs_calendar_query")
        server.activate(android)
        status = _json_request(f"{url}/api/phone-bridge/status")
        assert status["platform"] == "android"
        assert status["fgs_bridge_enabled"] is True
        assert status["pip_bridge_enabled"] is False
        heartbeat = datetime.fromisoformat(status["fgs_bridge_updated_at"])
        assert 0 <= (datetime.now(timezone.utc) - heartbeat).total_seconds() < 15
        assert "fgs_bridge_updated_at" not in android.phone_bridge
        # An explicit stale heartbeat must still exercise the runtime's gate.
        android.phone_bridge["fgs_bridge_updated_at"] = "2000-01-01T00:00:00+00:00"
        server.activate(android)
        status = _json_request(f"{url}/api/phone-bridge/status")
        assert status["fgs_bridge_updated_at"] == "2000-01-01T00:00:00+00:00"
        with pytest.raises(urllib.error.HTTPError) as exc:
            _json_request(url.replace(server.base_path, "") + "/api/phone-bridge/status")
        assert exc.value.code == 404
    finally:
        server.stop()
