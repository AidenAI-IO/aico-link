import json

import pytest

from runner.models import ToolCall, Trace
from runner.trace import apply_episode_tool_evidence, extract_trace, extract_step_screenshots, tool_execution_history, trace_has_skill_read

HISTORY = [
    {"type": "user", "content": "请打开设置"},
    {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
    {"type": "tool_result", "tool_name": "screenshot",
     "content": '{"width":1080,"height":1920,"format":"jpeg","size":4,"data":"AAAA"}'},
    {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap","point":{"x":540,"y":1200}}'},
    {"type": "tool_result", "tool_name": "touch_gesture",
     "content": '{"width":1080,"height":1920,"format":"jpeg","size":4,"data":"BBBB","action_output":"ok"}'},
    {"type": "assistant", "content": "已打开。"},
]

def test_extract_trace_collects_tool_calls_in_order():
    trace = extract_trace(HISTORY)
    assert trace.total_tool_calls == 2
    assert trace.tool_calls[0].tool == "screenshot"
    assert trace.tool_calls[1].tool == "touch_gesture"
    assert trace.tool_calls[1].input == {"type": "tap", "point": {"x": 540, "y": 1200}}
    assert trace.final_response == "已打开。"

def test_folded_trace_uses_episode_order_and_keeps_surviving_screenshot():
    def shell_exchange(command):
        return [
            {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
            {"type": "tool_result", "tool_name": "shell", "content": "ok"},
        ]

    first, second, latest = (shell_exchange(f"device-cli tap {x} 100") for x in (100, 200, 300))
    second[1]["metadata"] = {"has_screenshot": True}
    pending = shell_exchange("device-cli back")[0]
    fold = {"type": "conact_fold", "tool_name": "fold_subtask"}
    episode = {"events": first + [fold] + second + [fold] + latest}
    history = first + latest + [
        {"type": "state", "content": "Device CLI screenshot.", "attachments": [{"kind": "image"}]},
        pending,
        {"type": "assistant", "content": "<command>device-cli home</command>"},
    ]
    trace = extract_trace(tool_execution_history(history, episode))

    assert trace.total_tool_calls == 4
    assert [tc.input for tc in trace.tool_calls] == [
        json.loads(event["tool_input"]) for event in (first[0], second[0], latest[0], pending)
    ]
    assert apply_episode_tool_evidence(trace, episode)
    assert [tc.has_screenshot for tc in trace.tool_calls] == [False, True, True, False]
    assert not trace.tool_calls[-1].has_result
    assert trace.final_response == history[-1]["content"]

    # The recorder may finish an execution before its result reaches history.
    trace = extract_trace(tool_execution_history(first + latest[:1], episode))
    assert trace.total_tool_calls == 3
    assert trace.tool_calls[-1].has_result


def test_episode_tail_is_ignored_when_history_prefix_does_not_match():
    def shell_call(command):
        return {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})}

    result = {"type": "tool_result", "tool_name": "shell"}
    history = [shell_call("device-cli tap 100 200"), result]
    episode = {"events": [shell_call("device-cli tap 300 400"), result,
                          shell_call("device-cli app clipboard read"), result]}
    assert tool_execution_history(history, episode) == history


def test_extract_trace_marks_has_screenshot_when_data_present():
    trace = extract_trace(HISTORY)
    assert trace.tool_calls[0].has_screenshot is True
    assert trace.tool_calls[1].has_screenshot is True


def test_extract_trace_detects_case_insensitive_screenshot_observation_text():
    history = [
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": "Returned a Screenshot Observation after settling."},
    ]

    trace = extract_trace(history)

    assert trace.tool_calls[0].has_screenshot is True


def test_post_action_state_screenshot_is_associated_with_completed_tool():
    # Current daemon history separates the result from its screenshot observation.
    history = [
        {"type": "state", "attachments": [{"kind": "image"}]},
        {"type": "tool_call", "tool_name": "quick_action", "tool_input": '{"action":"home"}'},
        {"type": "tool_result", "tool_name": "quick_action", "content": '{"ok":true}'},
        {"type": "state", "content": "This image is the screenshot observation returned by the quick_action tool.",
         "attachments": [{"kind": "image", "mime_type": "image/jpeg"}]},
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": "type is required"},
        {"type": "assistant", "content": "done"},
    ]
    trace = extract_trace(history)
    assert [call.has_screenshot for call in trace.tool_calls] == [True, False]


@pytest.mark.parametrize("state", [
    {"type": "state", "content": "Device state", "attachments": [{"kind": "image"}]},
    {"type": "state", "content": "This image is the screenshot observation returned by the other_tool tool.",
     "attachments": [{"kind": "image"}]},
    {"type": "state", "content": "This image is the screenshot observation returned by the quick_action tool."},
])
def test_unrelated_or_missing_state_image_is_not_screenshot_evidence(state):
    trace = extract_trace([
        {"type": "tool_call", "tool_name": "quick_action", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "quick_action", "content": "ok"},
        state,
    ])
    assert not trace.tool_calls[0].has_screenshot


def test_episode_recovers_screenshot_evidence_without_changing_failed_action():
    from runner.trace import apply_episode_tool_evidence

    trace = extract_trace([
        {"type": "tool_call", "tool_name": "open_app", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "open_app", "content": '{"ok":false}'},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [
        {"type": "tool_result", "tool_name": "open_app", "screenshot_ref": "artifacts/step_004.jpeg"},
    ]})
    assert trace.tool_calls[0].has_screenshot
    assert trace.tool_calls[0].is_error

def test_extract_step_screenshots_returns_base64_payloads():
    shots = extract_step_screenshots(HISTORY)
    assert len(shots) == 2
    assert shots[0] == ("screenshot", "AAAA")
    assert shots[1] == ("touch_gesture", "BBBB")

def test_extract_trace_handles_malformed_input_gracefully():
    history = [
        {"type": "tool_call", "tool_name": "screenshot", "tool_input": "not-json"},
        {"type": "tool_result", "tool_name": "screenshot", "content": "also-not-json"},
        {"type": "assistant", "content": ""},
    ]
    trace = extract_trace(history)
    assert trace.total_tool_calls == 1
    assert trace.tool_calls[0].input == {}
    assert trace.tool_calls[0].has_screenshot is False

def test_extract_trace_keeps_tool_call_without_result_before_next_call():
    history = [
        {"type": "tool_call", "tool_name": "enter_plan_mode", "tool_input": '{"reason":"complex"}'},
        {"type": "tool_call", "tool_name": "commit_plan", "tool_input": '{"plan":["step"]}'},
        {"type": "tool_result", "tool_name": "commit_plan", "content": '{"status":"committed"}'},
        {"type": "assistant", "content": "done"},
    ]

    trace = extract_trace(history)

    assert [tc.tool for tc in trace.tool_calls] == ["enter_plan_mode", "commit_plan"]
    assert trace.tool_calls[0].input == {"reason": "complex"}
    assert trace.total_tool_calls == 2


def test_extract_trace_captures_tool_error_status():
    history = [
        {"type": "tool_call", "tool_name": "bridge_contacts", "tool_input": '{"action":"query"}'},
        {"type": "tool_result", "tool_name": "bridge_contacts", "content": "Error: permission denied", "is_error": True},
        {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "screenshot", "content": "timeout", "tool_error": {"code": "timeout"}},
        {"type": "tool_call", "tool_name": "enter_text", "tool_input": '{"text":"test"}'},
        {"type": "tool_result", "tool_name": "enter_text", "content": '{"ok":true}'},
        {"type": "assistant", "content": "Entered text after error"},
    ]
    trace = extract_trace(history)
    assert [tc.is_error for tc in trace.tool_calls] == [True, True, False]


def test_extract_trace_reads_failed_payload_and_missing_results():
    history = [
        {"type": "tool_call", "tool_name": "bridge_contacts", "tool_input": '{"action":"query"}'},
        {"type": "tool_result", "tool_name": "bridge_contacts", "content": '{"ok": false, "error": "denied"}'},
        {"type": "tool_call", "tool_name": "enter_text", "tool_input": '{"text":"x"}'},
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap"}'},
    ]
    trace = extract_trace(history)
    # An ok:false payload fails like an error flag; calls without a result stay unfinished.
    assert [tc.is_error for tc in trace.tool_calls] == [True, False, False]
    assert [tc.has_result for tc in trace.tool_calls] == [True, False, False]


def test_apply_episode_tool_evidence_uses_episode_result_flags():
    from runner.trace import apply_episode_tool_evidence

    history = [
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap"}'},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": "ok"},
        {"type": "tool_call", "tool_name": "open_app", "tool_input": '{"app":"Settings"}'},
        {"type": "tool_result", "tool_name": "open_app", "content": "no mock response configured"},
    ]
    episode = {"events": [
        {"type": "tool_call", "tool_name": "touch_gesture"},
        {"type": "tool_result", "tool_name": "touch_gesture"},
        {"type": "tool_call", "tool_name": "open_app"},
        {"type": "tool_result", "tool_name": "open_app", "is_error": True},
    ]}
    trace = extract_trace(history)
    apply_episode_tool_evidence(trace, episode)
    assert [tc.is_error for tc in trace.tool_calls] == [False, True]

    # A misaligned episode is ignored instead of flagging the wrong call.
    trace = extract_trace(history)
    apply_episode_tool_evidence(trace, {"events": episode["events"][1:2]})
    assert [tc.is_error for tc in trace.tool_calls] == [False, False]
    apply_episode_tool_evidence(trace, None)
    assert [tc.is_error for tc in trace.tool_calls] == [False, False]


def test_post_action_verification_failure_still_counts_as_executed():
    from runner.trace import apply_episode_tool_evidence

    # The tap reached the device; only the stable-screen wait afterwards failed.
    history = [
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap","point":{"x":845,"y":477}}'},
        {"type": "tool_result", "tool_name": "touch_gesture",
         "content": "touch_gesture completed with output \"ok\", but stable-screen wait failed"},
    ]
    episode = {"events": [
        {"type": "tool_call", "tool_name": "touch_gesture"},
        {"type": "tool_result", "tool_name": "touch_gesture", "is_error": True,
         "tool_error": {"code": "tool_execution_failed", "details": {"action_completed": True}}},
    ]}
    trace = extract_trace(history)
    apply_episode_tool_evidence(trace, episode)
    assert trace.tool_calls[0].is_error is False

    # Without that marker, the device action itself failed.
    episode["events"][1]["tool_error"] = {"code": "tool_execution_failed"}
    trace = extract_trace(history)
    apply_episode_tool_evidence(trace, episode)
    assert trace.tool_calls[0].is_error is True


def test_perception_scores_normalized_coordinates_from_pixel_model_episode():
    # A pixel-coordinate model taps Settings on a 1179x2556 screenshot. History keeps
    # the raw pixels; the device received the normalized point recorded in the episode.
    from pathlib import Path

    from runner.assertions import evaluate_hard_assertions
    from runner.suite import load_suite
    from runner.trace import apply_episode_tool_evidence

    pixel = '{"type":"tap","point":{"x":996,"y":1219}}'
    normalized = {"type": "tap", "point": {"x": 845.5, "y": 477.1}}
    history = [
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": pixel},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": '{"ok": true}'},
    ]
    episode = {"events": [
        {"type": "visual_coordinate_mapping", "metadata": {
            "tool": "touch_gesture", "image_width": 1179, "image_height": 2556,
            "pixel_input": json.loads(pixel), "normalized_input": normalized,
        }},
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": pixel},
        {"type": "tool_result", "tool_name": "touch_gesture"},
    ]}
    suite = load_suite(Path(__file__).resolve().parents[1] / "suites" / "perception" / "perception_v1.json")
    task = next(task for task in suite.tasks if task.id == "find_settings_iphone")

    raw = extract_trace(history)
    assert evaluate_hard_assertions(raw, task.hard_assertions, timed_out=False).all_passed is False
    trace = extract_trace(history)
    apply_episode_tool_evidence(trace, episode)
    assert trace.tool_calls[0].input == normalized
    assert evaluate_hard_assertions(trace, task.hard_assertions, timed_out=False).all_passed is True

    # A trailing call still running when history was captured keeps the earlier evidence.
    pending = history + [{"type": "tool_call", "tool_name": "touch_gesture", "tool_input": pixel}]
    trace = extract_trace(pending)
    apply_episode_tool_evidence(trace, episode)
    assert trace.tool_calls[0].input == normalized
    assert trace.tool_calls[1].has_result is False
    assert evaluate_hard_assertions(trace, task.hard_assertions, timed_out=False).all_passed is True


def test_trace_has_skill_read_detects_matching_tool_call():
    trace = Trace(
        tool_calls=[
            ToolCall(step=1, tool="skill_list", input={}),
            ToolCall(step=2, tool="skill_read", input={"name": "device-operator"}),
        ],
        final_response="ok",
        total_tool_calls=2,
        total_duration_ms=0,
    )

    assert trace_has_skill_read(trace, "device-operator") is True
    assert trace_has_skill_read(trace, "other-skill") is False


def test_tool_result_evidence_keeps_failures_without_image_payloads():
    from runner.trace import tool_result_evidence
    result = tool_result_evidence([{
        "type": "tool_result", "tool_name": "touch_gesture", "is_error": True,
        "content": '{"data":"BASE64_IMAGE","width":1080,"action_output":"unknown operation: drag_start"}',
    }])
    assert result[0]["is_error"] is True
    assert "unknown operation: drag_start" in result[0]["content"]
    assert "BASE64_IMAGE" not in result[0]["content"]


def test_handoff_is_detected_from_result_not_just_attempted_call():
    from runner.trace import human_handoff_requested
    assert not human_handoff_requested([{"type": "tool_call", "tool_name": "request_user_action"}])
    assert human_handoff_requested([{"type": "tool_result", "tool_name": "request_user_action",
        "content": '{"status":"HUMAN_HANDOFF_REQUESTED","reason":"stuck"}'}])


@pytest.mark.parametrize("tool", ["screenshot", "touch_gesture"])
@pytest.mark.parametrize("result_has_tool_name", [False, True])
def test_tool_result_evidence_removes_data_only_images(tool, result_has_tool_name):
    from runner.trace import tool_result_evidence

    result = {"type": "tool_result", "content": '{"data":"BASE64_IMAGE","action_output":"ok"}'}
    if result_has_tool_name:
        result["tool_name"] = tool
    history = [{"type": "tool_call", "tool_name": tool}, result]

    evidence = tool_result_evidence(history)

    assert json.loads(evidence[0]["content"]) == {"action_output": "ok"}
    assert "BASE64_IMAGE" in history[1]["content"]


def test_tool_result_evidence_preserves_non_image_data():
    from runner.trace import tool_result_evidence

    history = [{"type": "tool_result", "tool_name": "skill_read", "content": '{"data":"skill contents"}'}]

    assert tool_result_evidence(history) == history


@pytest.mark.parametrize("suffix, recover", [("", True), ('; echo "EXIT:$?"', True), ("; eval \"$extra\"", False)])
def test_episode_evidence_recovers_redacted_app_data_args_from_literal_shell(suffix, recover):
    from runner.trace import apply_episode_tool_evidence

    command = '''device-cli app contacts query '{"query":"A && B"}' '''.strip() + suffix
    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
        {"type": "tool_result", "tool_name": "shell", "content": "omitted"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": "bridge_contacts", "input": {}, "is_error": True, "not_dispatched": True},
        ]},
    }]})
    call, = trace.tool_calls[0].device_cli_calls
    assert call.input == ({"action": "query", "query": "A && B"} if recover else {})
    assert call.is_error and call.not_dispatched


@pytest.mark.parametrize("command, recorded, expected", [
    ('device-cli app contacts query --query Biden --limit 5; echo "EXIT:$?"',
     ["bridge_contacts"], [{"action": "query", "query": "Biden", "limit": 5}]),
    ("device-cli app clipboard write 'A; B' && echo 'device-cli app clipboard read' "
     "&& device-cli app clipboard read > /tmp/clip.txt; wc -c < /tmp/clip.txt; od -c /tmp/clip.txt | head -20",
     ["bridge_clipboard", "bridge_clipboard"], [{"action": "write", "text": "A; B"}, {"action": "read"}]),
    ("device-cli app clipboard write 'marker' && echo extra && device-cli app clipboard read",
     ["bridge_clipboard"], [{}]),
    ('device-cli app contacts query --query "$NAME"; echo extra', ["bridge_contacts"], [{}]),
    # type --at records its focusing tap, with or without the "--" separator.
    *[(f"device-cli type --at 120 340 {text} && device-cli app contacts query --query Biden; echo extra",
       ["touch_gesture", "enter_text", "bridge_contacts"], [{}, {}, {"action": "query", "query": "Biden"}])
      for text in ("hello", "-- --help")],
])
def test_episode_recovers_literal_cli_arguments_with_shell_diagnostics(command, recorded, expected):
    from runner.trace import apply_episode_tool_evidence, is_device_cli_shell

    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
        {"type": "tool_result", "tool_name": "shell"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": name, "input": {}, "is_error": False} for name in recorded
        ]},
    }]})
    outer, = trace.tool_calls
    assert [call.input for call in outer.device_cli_calls] == expected
    assert not is_device_cli_shell(outer)


@pytest.mark.parametrize("suffix, tools, recovered", [
    (" && device-cli tap 142 590", ["bridge_clipboard", "touch_gesture"], True),
    (" && device-cli tap 142 590", ["bridge_clipboard"], False),
    (" && printf nope", ["bridge_clipboard"], False),
])
def test_mixed_cli_batch_recovers_only_aligned_recorded_arguments(suffix, tools, recovered):
    from runner.trace import apply_episode_tool_evidence

    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({
            "command": "device-cli app clipboard write 'marker && text'" + suffix,
        })},
        {"type": "tool_result", "tool_name": "shell", "content": "omitted"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": name, "input": {}, "is_error": False} for name in tools
        ]},
    }]})
    calls = trace.tool_calls[0].device_cli_calls
    assert [call.tool for call in calls] == tools
    assert calls[0].input == ({"action": "write", "text": "marker && text"} if recovered else {})


@pytest.mark.parametrize("flags, recovered", [
    ("--start=2037-11-18T00:00:00+08:00 --end 2037-11-19T00:00:00+08:00", True),
    ("--from 2037-11-18T00:00:00+08:00 --end=2037-11-19T00:00:00+08:00", True),
    ("--from 2037-11-18T00:00:00+08:00 --start 2037-11-18T00:00:00+08:00 --end 2037-11-19T00:00:00+08:00", False),
])
def test_episode_evidence_recovers_calendar_query_aliases(flags, recovered):
    from runner.trace import apply_episode_tool_evidence

    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({
            "command": f"device-cli app calendar query {flags}",
        })},
        {"type": "tool_result", "tool_name": "shell"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": "bridge_calendar", "input": {}, "is_error": False},
        ]},
    }]})
    call, = trace.tool_calls[0].device_cli_calls
    assert call.input == ({"action": "query", "from": "2037-11-18T00:00:00+08:00",
                           "to": "2037-11-19T00:00:00+08:00"} if recovered else {})


def test_episode_evidence_recovers_calendar_flags_from_a_batch():
    from runner.trace import apply_episode_tool_evidence

    command = ("device-cli app calendar create --title 'Weekly sync' --start-at 2037-01-01T10:00:00Z "
               "--alarm-minutes-before=10 --all-day && device-cli app calendar delete --event-id e1")
    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
        {"type": "tool_result", "tool_name": "shell"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": "bridge_calendar", "input": {}, "is_error": False},
            {"tool": "bridge_calendar", "input": {}, "is_error": True},
        ]},
    }]})
    create, delete = trace.tool_calls[0].device_cli_calls
    assert create.input == {"action": "create", "title": "Weekly sync", "start_at": "2037-01-01T10:00:00Z",
                            "alarm_minutes_before": 10, "all_day": True}
    assert delete.input == {"action": "delete", "event_id": "e1"}
    assert delete.is_error


def test_episode_evidence_recovers_contact_and_notification_flags_from_a_batch():
    from runner.trace import apply_episode_tool_evidence

    command = ("device-cli app contacts update --contact-id c1 --phone-number +15550100 "
               "--phone-number=+15550101 --email a@example.test --email=b@example.test "
               "&& device-cli app notification send --title Reminder --sound=false --badge 0")
    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
        {"type": "tool_result", "tool_name": "shell"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "metadata": {"device_cli_calls": [
            {"tool": "bridge_contacts", "input": {}, "is_error": False},
            {"tool": "bridge_notification", "input": {}, "is_error": True},
        ]},
    }]})
    contacts, notification = trace.tool_calls[0].device_cli_calls
    assert contacts.input == {"action": "update", "contact_id": "c1", "phone_numbers": ["+15550100", "+15550101"],
                              "emails": ["a@example.test", "b@example.test"]}
    assert notification.input == {"action": "send", "title": "Reminder", "sound": False, "badge": 0}
    assert notification.is_error


@pytest.mark.parametrize("failed, recovered", [(True, True), (False, False)])
def test_short_circuited_cli_chain_recovers_only_recorded_prefix(failed, recovered):
    from runner.trace import apply_episode_tool_evidence

    command = "device-cli app clipboard write A && device-cli app contacts query --query X && device-cli app clipboard read"
    trace = extract_trace([
        {"type": "tool_call", "tool_name": "shell", "tool_input": json.dumps({"command": command})},
        {"type": "tool_result", "tool_name": "shell"},
    ])
    assert apply_episode_tool_evidence(trace, {"events": [{
        "type": "tool_result", "tool_name": "shell", "is_error": True, "metadata": {"device_cli_calls": [
            {"tool": "bridge_clipboard", "input": {"action": "write"}, "is_error": False},
            {"tool": "bridge_contacts", "input": {"action": "query"}, "is_error": failed},
        ]},
    }]})
    write, query = trace.tool_calls[0].device_cli_calls
    assert write.input == ({"action": "write", "text": "A"} if recovered else {"action": "write"})
    assert query.is_error == failed


@pytest.mark.parametrize("with_fold", [False, True])
def test_merge_delegated_execution_preserves_episode_evidence_and_metrics(with_fold):
    from runner.trace import (
        apply_episode_tool_evidence,
        created_agent_task_ids,
        merge_delegated_episode,
        merge_delegated_history,
        tool_execution_history,
    )

    fg_history = [
        {"type": "user", "content": "Tap Settings"},
        {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Tap Settings"})},
        {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-1", "status": "queued"})},
        {"type": "assistant", "content": "I'm on it."},
    ]
    assert created_agent_task_ids(fg_history) == ["task-1"]

    fg_episode = {
        "id": "ep-fg",
        "events": [
            {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Tap Settings"})},
            {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-1", "status": "queued"})},
        ],
        "retrieved_memory_refs": ["mem-fg"],
        "extra": {
            "prompt_tokens": 100, "completion_tokens": 10, "total_tokens": 110,
            "llm_calls": 2, "llm_time_ms": 300, "cost_usd": 0.001, "cost_reported_calls": 2,
            "cost_source": "openrouter", "first_token_time_ms": 120,
        },
    }
    worker_events = [
        {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "screenshot", "content": "ok", "screenshot_ref": "shots/1.jpg"},
    ]
    if with_fold:
        worker_events.append({"type": "conact_fold", "tool_name": "fold_subtask"})
    worker_events.extend([
        {
            "type": "visual_coordinate_mapping",
            "metadata": {"tool": "touch_gesture", "normalized_input": {"type": "tap", "point": {"x": 800, "y": 500}}},
        },
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": json.dumps({"type": "tap", "point": {"x": 320, "y": 200}})},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": json.dumps({"ok": True}), "duration_ms": 45},
    ])
    worker_episode = {
        "id": "ep-w1",
        "task_id": "task-1",
        "events": worker_events,
        "retrieved_memory_refs": ["mem-w1"],
        "outcome": {"success": True, "final_answer": "Settings is now open."},
        "extra": {
            "prompt_tokens": 400, "completion_tokens": 40, "total_tokens": 440,
            "llm_calls": 3, "llm_time_ms": 900, "cost_usd": 0.004, "cost_reported_calls": 3,
            "cost_source": "openrouter",
        },
    }
    task_details = [{"task": {"id": "task-1", "status": "completed", "result": "Settings is now open."}, "timeline": {"steps": []}}]

    merged_history = merge_delegated_history(fg_history, task_details, [worker_episode])
    merged_episode = merge_delegated_episode(fg_episode, task_details, [worker_episode])

    trace = extract_trace(tool_execution_history(merged_history, merged_episode))
    assert apply_episode_tool_evidence(trace, merged_episode) is True
    assert trace.final_response == "Settings is now open."
    assert [tc.tool for tc in trace.tool_calls] == ["create_agent_task", "screenshot", "touch_gesture"]
    assert trace.tool_calls[1].has_screenshot is True
    assert trace.tool_calls[2].input == {"type": "tap", "point": {"x": 800, "y": 500}}
    assert merged_episode["retrieved_memory_refs"] == ["mem-fg", "mem-w1"]
    assert merged_episode["extra"]["total_tokens"] == 550
    assert merged_episode["extra"]["llm_calls"] == 5
    assert merged_episode["extra"]["cost_usd"] == pytest.approx(0.005)


def test_merge_delegated_history_does_not_leak_interim_ack_when_worker_result_empty():
    from runner.trace import merge_delegated_history

    fg_history = [
        {"type": "user", "content": "Open Clock"},
        {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Open Clock"})},
        {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-1", "status": "queued"})},
        {"type": "assistant", "content": "I'm on it."},
    ]
    task_details = [{"task": {"id": "task-1", "status": "completed", "result": ""}, "timeline": {"steps": []}}]
    merged = merge_delegated_history(fg_history, task_details, [])
    assert extract_trace(merged).final_response == ""


def test_delegated_task_response_text_prefers_full_completed_episode_over_truncated_task_result():
    from runner.trace import delegated_task_response_text

    prefix = "Analysis: " + ("x" * 200)
    full_answer = prefix + "\n<final_answer>(b)</final_answer>"
    truncated_result = prefix + "…"
    task_details = [{"task": {"id": "task-1", "status": "completed", "result": truncated_result}, "timeline": {"steps": []}}]
    # Finished episodes persisted by the daemon carry status="active".
    worker_episodes = [{
        "id": "ep-w1",
        "task_id": "task-1",
        "status": "active",
        "outcome": {"success": True, "final_answer": full_answer},
    }]
    assert delegated_task_response_text(task_details, worker_episodes) == full_answer
    # Running or interrupted episodes must NOT override task.result.
    in_progress = [{
        "id": "ep-w1",
        "task_id": "task-1",
        "status": "running",
        "outcome": {"success": True, "final_answer": full_answer},
    }]
    assert delegated_task_response_text(task_details, in_progress) == truncated_result
    # Without a completed episode answer, fall back to task.result.
    assert delegated_task_response_text(task_details, []) == truncated_result
    # Rejected/unsuccessful episodes must NOT supply final_answer when task.result is empty.
    rejected_ep = [{
        "id": "ep-w2",
        "task_id": "task-1",
        "status": "active",
        "outcome": {"success": False, "final_answer": "unverified draft answer"},
    }]
    empty_with_error = [{"task": {"id": "task-1", "status": "failed", "result": "", "error": "verifier rejected"}, "timeline": {"steps": []}}]
    assert delegated_task_response_text(empty_with_error, rejected_ep) == "verifier rejected"
    assert delegated_task_response_text([], rejected_ep) == ""


def test_partial_worker_fold_does_not_drop_foreground_calls_and_empty_worker_clears_fg_outcome():
    from runner.trace import merge_delegated_episode, merge_delegated_history, tool_execution_history

    fg_history = [
        {"type": "tool_call", "tool_name": "recall_memory", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "recall_memory", "content": json.dumps({"results": []})},
        {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Tap"})},
        {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-1", "status": "queued"})},
        {"type": "assistant", "content": "I'm on it."},
    ]
    worker_episode = {
        "id": "ep-w1",
        "task_id": "task-1",
        "status": "active",
        "events": [
            {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
            {"type": "tool_result", "tool_name": "screenshot", "content": "ok"},
            {"type": "conact_fold", "tool_name": "fold_subtask"},
            {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": "{}"},
            {"type": "tool_result", "tool_name": "touch_gesture", "content": json.dumps({"ok": True})},
        ],
        "outcome": {"success": True, "final_answer": "Done."},
    }
    task_details = [{"task": {"id": "task-1", "status": "completed", "result": "Done."}, "timeline": {"steps": []}}]

    # Foreground episode missing + Worker has conact_fold: foreground calls must stay intact.
    merged_history = merge_delegated_history(fg_history, task_details, [worker_episode])
    merged_episode = merge_delegated_episode(None, task_details, [worker_episode], expected_task_ids=["task-1"])
    assert merged_episode["events_incomplete"] is True
    reconstructed = tool_execution_history(merged_history, merged_episode)
    assert [tc.tool for tc in extract_trace(reconstructed).tool_calls] == [
        "recall_memory", "create_agent_task", "screenshot", "touch_gesture"
    ]

    # Empty Worker result + missing Worker episode must drop copied foreground outcome ("I'm on it.").
    fg_episode_with_ack = {
        "id": "ep-fg",
        "events": [],
        "outcome": {"success": True, "final_answer": "I'm on it."},
    }
    empty_details = [{"task": {"id": "task-1", "status": "completed", "result": ""}, "timeline": {"steps": []}}]
    merged_empty = merge_delegated_episode(fg_episode_with_ack, empty_details, [], expected_task_ids=["task-1"])
    assert "outcome" not in merged_empty


def test_merge_delegated_episode_marks_incomplete_metrics_when_participant_missing():
    from runner.metrics import derive_episode_metrics, derive_history_metrics
    from runner.trace import merge_delegated_episode

    fg_history = [
        {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": "{}", "usage": {"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25}},
        {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-1", "status": "queued"})},
    ]
    fg_episode = {
        "id": "ep-fg",
        "events": [],
        "extra": {"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25, "llm_calls": 1, "cost_usd": 0.001, "cost_reported_calls": 1},
    }
    worker_episode = {
        "id": "ep-w1",
        "task_id": "task-1",
        "events": [],
        "extra": {"prompt_tokens": 80, "completion_tokens": 15, "total_tokens": 95, "llm_calls": 2, "cost_usd": 0.004, "cost_reported_calls": 2},
    }
    task_details = [{"task": {"id": "task-1", "status": "completed", "result": "ok"}}]

    # Missing foreground episode must not emit worker-only 95 tokens or keep foreground-only 25 tokens.
    merged_no_fg = merge_delegated_episode(None, task_details, [worker_episode], expected_task_ids=["task-1"])
    assert "total_tokens" not in merged_no_fg["extra"]
    assert "cost_usd" not in merged_no_fg["extra"]
    combined = {**derive_history_metrics(fg_history), **derive_episode_metrics(merged_no_fg)}
    assert combined["total_tokens"] is None
    assert combined["cost_usd"] is None
    assert combined["llm_calls"] is None

    # Missing one of two expected worker episodes must also keep aggregate metrics unknown.
    merged_missing_worker = merge_delegated_episode(
        fg_episode,
        task_details,
        [worker_episode],
        expected_task_ids=["task-1", "task-2"],
    )
    assert "total_tokens" not in merged_missing_worker["extra"]
    combined_missing = {**derive_history_metrics(fg_history), **derive_episode_metrics(merged_missing_worker)}
    assert combined_missing["total_tokens"] is None
    assert combined_missing["cost_usd"] is None

    # Missing all worker episodes while foreground exists must not emit foreground-only totals.
    merged_fg_only = merge_delegated_episode(fg_episode, task_details, [], expected_task_ids=["task-1"])
    combined_fg_only = {**derive_history_metrics(fg_history), **derive_episode_metrics(merged_fg_only)}
    assert combined_fg_only["total_tokens"] is None
    assert combined_fg_only["cost_usd"] is None

    # With all participants present, preserve exact summed totals.
    merged_complete = merge_delegated_episode(fg_episode, task_details, [worker_episode], expected_task_ids=["task-1"])
    combined_complete = {**derive_history_metrics(fg_history), **derive_episode_metrics(merged_complete)}
    assert combined_complete["total_tokens"] == 120
    assert combined_complete["llm_calls"] == 3
    assert combined_complete["cost_usd"] == pytest.approx(0.005)
