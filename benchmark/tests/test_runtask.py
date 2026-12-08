import json
from pathlib import Path

from PIL import Image
import pytest

from runner.agent_client import AgentRequestError, AgentTimeoutError, ChatResponse, ToolInvokeResult
from runner.judge import JudgeConfig, JudgeOutput
from runner.metrics import aggregate
from runner.models import RubricVerdict
from runner.reset import SetupAssertionError
from runner.runtask import run_one_task
from runner.suite import (
    HardAssertions,
    MockEnvironmentSpec,
    RequiredToolCallSpec,
    RubricItem,
    Suite,
    TaskSpec,
    TraceObservationSpec,
    load_suite,
)
import runner.runtask as runtask_mod


@pytest.mark.parametrize("task_id,tool_names,expected_status", [
    ("type_long_mixed_text", ["enter_text"], "passed"),
    ("drag_app_icon", ["touch_gesture", "touch_gesture"], "failed"),
])
def test_phone_control_successful_action_count_reaches_visual_judge(
    tmp_path: Path, monkeypatch, task_id, tool_names, expected_status
):
    suite = load_suite(Path(__file__).parents[1] / "suites" / "phone_control_v1.json")
    task = next(task for task in suite.tasks if task.id == task_id)
    history = []
    for index, tool_name in enumerate(tool_names):
        gesture = "drag_start" if index == 0 else "drag_release"
        tool_input = {"text": "Aico test benchmark-2026!"} if tool_name == "enter_text" else {"type": gesture}
        history.extend([
            {"type": "tool_call", "tool_name": tool_name, "tool_input": json.dumps(tool_input)},
            {"type": "tool_result", "tool_name": tool_name, "content": '{"ok":true}'},
        ])
    history.append({"type": "assistant", "content": "Done"})
    judged = []

    def fake_judge(**kwargs):
        judged.append(kwargs)
        if task_id == "drag_app_icon":
            assert any("folder" in item.check for item in kwargs["rubric"])
        verdicts = [RubricVerdict(item.id, "no" if task_id == "drag_app_icon" and item.id == "icon_moved" else "yes", "visual evidence")
                    for item in kwargs["rubric"]]
        return JudgeOutput(verdicts, "", "key", "")

    monkeypatch.setattr(runtask_mod, "judge_task", fake_judge)
    result = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1,
        artifact_dir=tmp_path, judge_cfg=JudgeConfig(), judge_cache_dir=None,
        run_id="regression", timed_out=False,
    )
    assert len(judged) == 1
    assert judged[0]["task_prompt"] == result.task_prompt
    assert task.prompt in result.task_prompt
    assert result.status == expected_status
    assert result.hard_assertion_failures == []


@pytest.mark.parametrize("initial,has_image,expected_class", [
    ("no", True, "environment"), ("yes", True, "agent"),
    ("error", True, "evaluation"), ("yes", False, "evaluation"),
])
def test_precondition_is_checked_before_scoring_action_failure(tmp_path, monkeypatch, initial, has_image, expected_class):
    precondition = RubricItem("start", "A populated editable field is visible.", scope="precondition")
    task = TaskSpec(id="clear", category="single_step", prompt="Clear it", description_for_judge="Clear the field",
                    rubric=[precondition, RubricItem("empty", "Field is empty")],
                    hard_assertions=HardAssertions(min_tool_calls=1))
    suite = Suite(name="synthetic", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    pre = tmp_path / "pre.jpg"
    if has_image:
        Image.new("RGB", (10, 10)).save(pre)
    calls = []

    def judge(**kwargs):
        calls.append(kwargs)
        assert kwargs["post_screenshot"] is None and kwargs["trace"] == {} and kwargs["final_response"] == ""
        if initial == "error":
            raise RuntimeError("judge unavailable")
        return JudgeOutput([RubricVerdict("start", initial, "Starting field checked")], "", "key", "")

    monkeypatch.setattr("runner.judge.judge_task", judge)
    result = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=[{"type": "assistant", "content": "Done"}],
        attempt=1, artifact_dir=tmp_path, judge_cfg=JudgeConfig(), judge_cache_dir=None,
        run_id="test", timed_out=False, pre_screenshot=pre,
    )
    assert result.metrics["failure_class"] == expected_class
    assert result.metrics["agent_eligible"] is (expected_class == "agent")
    assert result.rubric_total == 1
    assert len(calls) == int(has_image)


def test_valid_precondition_only_scores_the_action_rubric(tmp_path, monkeypatch):
    pre = tmp_path / "pre.jpg"
    Image.new("RGB", (10, 10)).save(pre)
    checks = [RubricItem("start", "Start state", scope="precondition"), RubricItem("done", "Result state")]
    task = TaskSpec(id="task", category="single_step", prompt="Do it", description_for_judge="Do it",
                    rubric=checks, hard_assertions=HardAssertions())
    suite = Suite(name="synthetic", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    called = []

    def precondition(**kwargs):
        called.append("pre")
        return JudgeOutput([RubricVerdict("start", "yes", "Ready")], "", "key", "")

    def outcome(**kwargs):
        called.append("outcome")
        assert [item.id for item in kwargs["rubric"]] == ["done"]
        return JudgeOutput([RubricVerdict("done", "yes", "Done")], "", "key", "")

    monkeypatch.setattr("runner.judge.judge_task", precondition)
    monkeypatch.setattr(runtask_mod, "judge_task", outcome)
    result = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=[{"type": "assistant", "content": "Done"}],
        attempt=1, artifact_dir=tmp_path, judge_cfg=JudgeConfig(), judge_cache_dir=None,
        run_id="test", timed_out=False, pre_screenshot=pre,
    )
    assert called == ["pre", "outcome"]
    assert result.status == "passed" and result.metrics["agent_eligible"] is True
    assert result.rubric_pass_count == result.rubric_total == 1
    assert result.metrics["precondition_verdicts"][0]["id"] == "start"


@pytest.mark.parametrize("has_rubric,has_tool_call,expected_status", [
    (True, True, "skipped"),
    (True, False, "failed"),
    (False, True, "passed"),
])
def test_no_judge_does_not_count_unscored_tasks_as_success(
    tmp_path, has_rubric, has_tool_call, expected_status
):
    task = TaskSpec(
        id="open_settings", category="navigation", prompt="Open Settings",
        description_for_judge="Settings is open",
        rubric=[RubricItem(id="opened", check="Settings is open")] if has_rubric else [],
        hard_assertions=HardAssertions(min_tool_calls=1),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    history = [
        {"type": "tool_call", "tool_name": "unrelated_tool", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "unrelated_tool", "content": "ok"},
    ] if has_tool_call else []
    history.append({"type": "assistant", "content": "Done"})
    result = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1,
        artifact_dir=tmp_path, judge_cfg=None, judge_cache_dir=None,
        run_id="regression", timed_out=False,
    )
    assert result.status == expected_status
    scores = aggregate([result])
    if expected_status == "skipped":
        assert result.metrics["success"] is None
        assert result.metrics["quality_score"] is None
        assert result.metrics["agent_eligible"] is False
        assert result.metrics["judging_disabled"] is True
        assert scores["pass_at_1"]["eligible_tasks"] == 0
        assert scores["pass_at_1"]["value"] is None
        assert (tmp_path / "trace.json").exists()
    else:
        assert result.metrics["success"] is (expected_status == "passed")
        assert scores["pass_at_1"]["eligible_tasks"] == 1


class FakeClient:
    def __init__(self, response="ok"):
        self.response = response
        self.messages = []
        self.attachments = []
        self.skill_requests = []

    def health(self):
        return True

    def clear_history(self, timeout=30):
        pass

    def recover_after_timeout(self, timeout_sec=90, poll_sec=3.0):
        return True

    def invoke_tool(self, name, args):
        raise AssertionError(f"unexpected tool invoke: {name}")

    def chat(self, message, timeout_sec=None, attachments=None, skills=None):
        self.messages.append(message)
        self.attachments.append(attachments)
        self.skill_requests.append(list(skills or []))
        return ChatResponse(
            response=self.response,
            history=[{"type": "assistant", "content": self.response}],
        )


@pytest.mark.parametrize("behavior", ["replace", "append", "read_error", "missing_fixture", "timeout"])
def test_memory_update_is_verified_from_storage(tmp_path: Path, monkeypatch, behavior):
    old = {"id": "old", "type": "preference", "content": "dark mode"}
    new = {"id": "new", "type": "preference", "content": "light mode"}
    observation = {"query": {"limit": 100}, "expected_count": 1}
    suite = Suite(name="memory", global_reset={}, tasks=[], sha256="sha", source_path=tmp_path / "suite.json")
    task = TaskSpec(
        id="update", category="memory", description_for_judge="Update theme", prompt="Use light mode",
        rubric=[RubricItem(id="current", check="Only light mode is current")],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=1),
        setup=[
            {"type": "seed_memory", "memories": [old]},
            {"type": "assert_memory", **observation, "expected": [{"id": "old"}]},
        ],
        memory_assertions={**observation, "expected": [{"content_contains": "light mode"}]},
    )

    class MemoryClient(FakeClient):
        def __init__(self):
            super().__init__()
            self.memories = []
            self.reads = 0

        def seed_memory(self, memory, timeout=30):
            if behavior != "missing_fixture":
                self.memories.append(dict(memory))

        def invoke_tool(self, name, args, timeout=30):
            assert name == "recall_memory"
            self.reads += 1
            if behavior == "read_error" and self.messages:
                raise AgentRequestError("storage unavailable")
            return ToolInvokeResult(json.dumps({"results": self.memories}), False, 1)

        def chat(self, *args, **kwargs):
            super().chat(*args, **kwargs)
            if behavior == "timeout":
                raise AgentTimeoutError("task timed out")
            self.memories = [*self.memories, new] if behavior == "append" else [new]
            return ChatResponse(response="Updated", history=[
                {"type": "tool_call", "tool_name": "save_memory", "tool_input": json.dumps(new)},
                {"type": "tool_result", "tool_name": "save_memory", "content": json.dumps({"id": "new"})},
                {"type": "assistant", "content": "Updated"},
            ])

    judged = []

    def judge(**kwargs):
        judged.append(kwargs)
        return JudgeOutput([RubricVerdict("current", "yes", "Stored light mode")], "", "key", "")

    monkeypatch.setattr(runtask_mod, "judge_task", judge)
    client = MemoryClient()
    result = run_one_task(client, suite, task, 1, tmp_path / "artifacts", JudgeConfig(), None, "run")

    if behavior == "missing_fixture":
        assert client.messages == []
        assert result.metrics["first_failure_stage"] == "setup"
        assert result.metrics["agent_eligible"] is False
    elif behavior == "timeout":
        assert result.status == "timeout"
        assert client.reads == 1
    elif behavior == "read_error":
        assert result.status == "judge_error"
        assert result.metrics["success"] is None
        assert result.metrics["agent_eligible"] is False
        assert result.metrics["failure_class"] == "evaluation"
    else:
        assert result.status == ("passed" if behavior == "replace" else "failed")
        assert result.hard_assertions.memory_state is (behavior == "replace")
        assert result.metrics["tool_calls"] == 1
        assert client.reads == 2
        trace = json.loads((tmp_path / "artifacts" / "trace.json").read_text())
        assert trace["memory_state"] == client.memories
        assert "pre_screenshot_error" not in result.metrics
        assert "post_screenshot_error" not in result.metrics
    if behavior == "replace":
        assert judged[0]["trace"]["memory_state"] == [new]
        assert json.loads(judged[0]["trace"]["tool_results"][0]["content"]) == {"id": "new"}
    else:
        assert judged == []


def test_run_one_task_marks_setup_assertion_as_failed(tmp_path: Path, monkeypatch):
    suite = Suite(
        name="memory",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="memory_update",
        category="memory",
        description_for_judge="Update memory.",
        prompt="check memory",
        rubric=[],
        hard_assertions=HardAssertions(),
    )

    def fail_setup(*args, **kwargs):
        raise SetupAssertionError("expected revision 2")

    monkeypatch.setattr(runtask_mod, "prepare_task_isolation", fail_setup)

    result = run_one_task(
        FakeClient(), suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "failed"
    assert result.metrics["error"] == "setup assertion: expected revision 2"
    assert result.metrics["failure_event_ref"] == "setup_failure.json"
    assert result.metrics["agent_eligible"] is False
    assert result.metrics["failure_class"] == "environment"


def test_run_one_task_does_not_count_pre_execution_agent_error_as_agent_failure(
    tmp_path: Path,
):
    suite = Suite(
        name="provider_error",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="open_settings",
        category="single_step",
        description_for_judge="Open Settings.",
        prompt="Open Settings.",
        rubric=[],
        hard_assertions=HardAssertions(),
    )

    class BrokenClient(FakeClient):
        def chat(self, *args, **kwargs):
            raise RuntimeError("missing provider API key")

    result = run_one_task(
        BrokenClient(), suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "failed"
    assert result.metrics["success"] is None
    assert result.metrics["agent_eligible"] is False
    assert result.metrics["failure_class"] == "unknown"


@pytest.mark.parametrize("has_rubric", [False, True, "precondition"])
def test_run_one_task_applies_environment_state_assertions(tmp_path: Path, monkeypatch, has_rubric):
    suite = Suite(
        name="mobilegym",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="find_target",
        category="multi_step",
        description_for_judge="Open the exact target.",
        prompt="open target",
        rubric=[RubricItem(id="opened", check="Target is open",
                           scope="precondition" if has_rubric == "precondition" else "outcome")] if has_rubric else [],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        environment_assertions={
            "route.path": "/item/scroll-item-083",
            "apps.scroll_lab.selectedItemId": "scroll-item-083",
        },
    )
    monkeypatch.setattr(runtask_mod, "prepare_task_isolation", lambda *args, **kwargs: None)
    monkeypatch.setattr(runtask_mod, "take_environment_screenshot", lambda *args, **kwargs: (360, 800))
    monkeypatch.setattr(
        runtask_mod,
        "read_environment_state",
        lambda *args, **kwargs: {
            "route": {"path": "/item/scroll-item-083"},
            "apps": {"scroll_lab": {"selectedItemId": "scroll-item-024"}},
        },
    )

    result = run_one_task(
        FakeClient(),
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
        environment_url="http://environment.test",
    )

    assert result.hard_assertions.environment_state is False
    if has_rubric == "precondition":
        assert result.status == "skipped"
        assert result.metrics["preconditions_pending"] is True
        assert result.metrics["agent_eligible"] is False
        assert result.metrics["environment_state_assertions"]
        assert aggregate([result])["pass_at_1"]["value"] is None
        return
    assert result.status == "failed"
    assert result.metrics["success"] is False
    assert result.metrics["agent_eligible"] is True
    assert result.metrics["first_failure_stage"] != "evaluation"
    assert "judging_disabled" not in result.metrics
    assert result.metrics["quality_score"] == 0.0
    assert aggregate([result])["pass_at_1"]["value"] == 0.0
    assert [failure.id for failure in result.hard_assertion_failures] == [
        "environment_state:apps.scroll_lab.selectedItemId"
    ]
    assert (tmp_path / "artifacts" / "environment_state.json").exists()


def test_missing_environment_state_invalidates_success_metrics():
    task = TaskSpec(
        id="missing_state", category="multi_step", description_for_judge="", prompt="",
        rubric=[], hard_assertions=HardAssertions(),
        environment_assertions={"route.path": "/item/scroll-item-083"},
    )
    result = runtask_mod.TaskResult(
        suite="mobilegym", run_id="run", task_id=task.id, category=task.category,
        attempt=1, status="passed", rubric=[],
        metrics={"success": True, "agent_eligible": True, "quality_score": 1.0},
    )
    runtask_mod._apply_environment_assertions(result, task, None, "state unavailable")
    assert result.status == "judge_error"
    assert result.metrics["success"] is None
    assert result.metrics["agent_eligible"] is False
    assert result.metrics["failure_class"] == "evaluation"
    assert result.metrics["quality_score"] is None


def test_run_one_task_includes_static_screenshot_dimensions(tmp_path: Path):
    screenshot_dir = tmp_path / "screenshots"
    screenshot_dir.mkdir()
    screenshot_path = screenshot_dir / "screen.jpg"
    Image.new("RGB", (37, 91), "white").save(screenshot_path, format="JPEG")

    suite = Suite(
        name="perception",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="tap_target",
        category="perception",
        description_for_judge="Tap the target.",
        prompt="tap the target",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        input_screenshot="screenshots/screen.jpg",
    )
    client = FakeClient("done")

    result = run_one_task(
        client, suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "passed"
    assert client.attachments[0] is not None
    attachment = client.attachments[0][0]
    assert attachment["width"] == 37
    assert attachment["height"] == 91


def test_run_one_task_uses_mock_screenshot_without_static_attachment(
    tmp_path: Path,
    monkeypatch,
):
    screenshot_dir = tmp_path / "screenshots"
    screenshot_dir.mkdir()
    fixture_path = screenshot_dir / "fixture.jpg"
    Image.new("RGB", (37, 91), "white").save(fixture_path, format="JPEG")
    suite = Suite(
        name="perception",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="tap_target",
        category="perception",
        description_for_judge="Tap the target.",
        prompt="tap the target",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        input_screenshot="screenshots/fixture.jpg",
        mock_environment=MockEnvironmentSpec(
            platform="ios",
            phone_bridge={},
            tools={},
            screen="screenshots/fixture.jpg",
            single_frame=True,
        ),
    )
    capture_calls = []

    def capture_fixture(environment_url, out_path, benchmark_task_id=None):
        capture_calls.append((environment_url, benchmark_task_id))
        out_path.write_bytes(fixture_path.read_bytes())
        return 37, 91

    monkeypatch.setattr(runtask_mod, "take_environment_screenshot", capture_fixture)
    client = FakeClient("done")
    artifact_dir = tmp_path / "artifacts"

    result = run_one_task(
        client,
        suite,
        task,
        1,
        artifact_dir,
        None,
        None,
        "run-1",
        environment_url="http://mock-environment.test",
    )

    assert result.status == "passed"
    assert client.attachments == [None]
    assert capture_calls == [("http://mock-environment.test", None)]
    with Image.open(artifact_dir / "pre.jpg") as image:
        assert image.size == (37, 91)
    assert not (artifact_dir / "post.jpg").exists()


def test_run_one_task_falls_back_to_fixture_for_mock_pre_artifact(
    tmp_path: Path,
    monkeypatch,
):
    screenshot_dir = tmp_path / "screenshots"
    screenshot_dir.mkdir()
    fixture_path = screenshot_dir / "fixture.jpg"
    Image.new("RGB", (37, 91), "white").save(fixture_path, format="JPEG")
    suite = Suite(
        name="perception",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="tap_target",
        category="perception",
        description_for_judge="Tap the target.",
        prompt="tap the target",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        input_screenshot="screenshots/fixture.jpg",
        mock_environment=MockEnvironmentSpec(
            platform="ios",
            phone_bridge={},
            tools={},
            screen="screenshots/fixture.jpg",
            single_frame=True,
        ),
    )

    def fail_capture(*args, **kwargs):
        raise RuntimeError("provider unavailable")

    monkeypatch.setattr(runtask_mod, "take_environment_screenshot", fail_capture)
    client = FakeClient("done")
    artifact_dir = tmp_path / "artifacts"

    result = run_one_task(
        client,
        suite,
        task,
        1,
        artifact_dir,
        None,
        None,
        "run-1",
        environment_url="http://mock-environment.test",
    )

    assert result.status == "passed"
    assert client.attachments == [None]
    assert result.metrics["pre_screenshot_error"] == "provider unavailable"
    assert (artifact_dir / "pre.jpg").read_bytes() == fixture_path.read_bytes()
    assert not (artifact_dir / "post.jpg").exists()


def test_run_one_task_keeps_dynamic_mock_screenshot_attachment_and_post_artifact(
    tmp_path: Path,
    monkeypatch,
):
    screenshot_dir = tmp_path / "screenshots"
    screenshot_dir.mkdir()
    fixture_path = screenshot_dir / "fixture.jpg"
    Image.new("RGB", (37, 91), "white").save(fixture_path, format="JPEG")
    suite = Suite(
        name="dynamic-mock",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="tap_target",
        category="perception",
        description_for_judge="Tap the target.",
        prompt="tap the target",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        input_screenshot="screenshots/fixture.jpg",
        mock_environment=MockEnvironmentSpec(
            platform="ios",
            phone_bridge={},
            tools={},
            screen="screenshots/fixture.jpg",
        ),
    )
    capture_calls = []

    def capture_post(environment_url, out_path, benchmark_task_id=None):
        capture_calls.append((environment_url, out_path.name, benchmark_task_id))
        Image.new("RGB", (37, 91), "black").save(out_path, format="JPEG")
        return 37, 91

    monkeypatch.setattr(runtask_mod, "take_environment_screenshot", capture_post)
    client = FakeClient("done")
    artifact_dir = tmp_path / "artifacts"

    result = run_one_task(
        client,
        suite,
        task,
        1,
        artifact_dir,
        None,
        None,
        "run-1",
        environment_url="http://mock-environment.test",
    )

    assert result.status == "passed"
    attachment = client.attachments[0][0]
    assert attachment["width"] == 37
    assert attachment["height"] == 91
    assert capture_calls == [
        ("http://mock-environment.test", "post.jpg", None),
    ]
    assert (artifact_dir / "pre.jpg").read_bytes() == fixture_path.read_bytes()
    assert (artifact_dir / "post.jpg").exists()


def test_run_one_task_leaves_rubric_unscored_without_judge(tmp_path: Path):
    suite = Suite(
        name="smoke",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="chat_smoke",
        category="diagnostic",
        description_for_judge="Smoke chat task.",
        prompt="ping",
        rubric=[RubricItem(id="responds", check="Agent responds.")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
    )

    result = run_one_task(
        FakeClient(), suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "skipped"
    assert result.hard_assertions.response_exists is True


def test_run_one_task_writes_consolidation_artifact_from_setup(
    tmp_path: Path, monkeypatch
):
    suite = Suite(
        name="reflection",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="reflection_case",
        category="memory",
        description_for_judge="Reflection contract.",
        prompt="confirm",
        rubric=[RubricItem(id="ok", check="responds")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        setup={"type": "seed_episode"},
    )

    monkeypatch.setattr(
        runtask_mod,
        "prepare_task_isolation",
        lambda *args, **kwargs: {
            "type": "seed_episode",
            "episode_id": "ep-1",
            "consolidated": True,
            "consolidation": {
                "episode_id": "ep-1",
                "status": "done",
                "assessment": {"goal_result": "unknown"},
                "memory_ids": [],
            },
        },
    )

    artifact_dir = tmp_path / "artifacts"
    result = run_one_task(
        FakeClient("done"), suite, task, 1, artifact_dir, None, None, "run-1"
    )

    assert result.status == "skipped"
    assert json.loads((artifact_dir / "consolidation.json").read_text())["assessment"]["goal_result"] == "unknown"
    assert not (artifact_dir / "setup.json").exists()


@pytest.mark.parametrize("setup_result, setup_path", [
    ({"device_prepare": {"recipe": "settings_page"}}, "device_prepare"),
    ({"device_prepare_fallback": {"recipe": "settings_page", "error": "HTTP 422"}}, "agent_fallback"),
    (None, None),
])
def test_run_one_task_records_how_the_start_state_was_built(tmp_path: Path, monkeypatch, setup_result, setup_path):
    suite = Suite(name="adb", global_reset={}, tasks=[], sha256="sha", source_path=tmp_path / "suite.json")
    task = TaskSpec(
        id="scroll", category="single_step", description_for_judge="Scroll.", prompt="scroll",
        rubric=[RubricItem(id="ok", check="responds")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        setup={"type": "agent_prompt", "prompt": "Open Settings."},
    )
    monkeypatch.setattr(runtask_mod, "prepare_task_isolation", lambda *args, **kwargs: setup_result)

    artifact_dir = tmp_path / "artifacts"
    result = run_one_task(FakeClient("done"), suite, task, 1, artifact_dir, None, None, "run-1")

    assert result.metrics.get("setup_path") == setup_path
    if setup_result is not None:
        assert json.loads((artifact_dir / "setup.json").read_text()) == setup_result


def test_run_one_task_preserves_empty_consolidation_artifact_before_recall_failure(
    tmp_path: Path, monkeypatch
):
    suite = Suite(
        name="reflection",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="reflection_recall_case",
        category="memory",
        description_for_judge="Recall a consolidated lesson.",
        prompt="confirm",
        rubric=[RubricItem(id="ok", check="responds")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=1),
        setup={"type": "seed_episode"},
        expected_recall_from_consolidation=True,
        expected_recalled_memory_tool="recall_device_memory",
    )
    consolidation = {
        "episode_id": "ep-1",
        "status": "done",
        "assessment": {"goal_result": "unknown"},
        "memory_ids": [],
    }
    monkeypatch.setattr(
        runtask_mod,
        "prepare_task_isolation",
        lambda *args, **kwargs: {
            "type": "seed_episode",
            "episode_id": "ep-1",
            "consolidated": True,
            "consolidation": consolidation,
        },
    )

    artifact_dir = tmp_path / "artifacts"
    result = run_one_task(
        FakeClient("done"), suite, task, 1, artifact_dir, None, None, "run-1"
    )

    assert result.status == "failed"
    assert json.loads((artifact_dir / "consolidation.json").read_text()) == consolidation
    assert result.metrics["consolidation_goal_result"] == "unknown"
    assert result.metrics["consolidation_memory_count"] == 0
    assert "non-empty consolidation memory_ids" in result.metrics["error"]


def test_run_one_task_fails_without_judge_when_expected_answer_is_wrong(tmp_path: Path):
    suite = Suite(
        name="persona",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="personamem_case",
        category="memory",
        description_for_judge="Choose the personalized option.",
        prompt="Choose one option.",
        rubric=[RubricItem(id="chooses_correct", check="Agent chooses correct option.")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
        expected_answer="(c)",
        answer_format="option_letter",
    )

    result = run_one_task(
        FakeClient("I choose <final_answer>(b)</final_answer>"),
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.status == "failed"
    assert result.metrics["expected_answer_match"] is False
    assert result.metrics["predicted_answer"] == "(b)"
    assert result.hard_assertion_failures[-1].id == "expected_answer"
    assert result.hard_assertion_failures[-1].requirement == "Final answer must be (c)."
    assert result.hard_assertion_failures[-1].actual == "Predicted answer was (b)."


def test_evaluate_task_history_applies_hard_assertions_and_expected_answer(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite = Suite(
        name="s",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "s.json",
    )
    task = TaskSpec(
        id="answer_case",
        category="single_step",
        description_for_judge="Answer C.",
        prompt="Pick C",
        rubric=[],
        hard_assertions=HardAssertions(
            min_tool_calls=0,
            max_tool_calls=2,
            response_required=True,
        ),
        expected_answer="(c)",
        answer_format="option_letter",
    )
    history = [{"type": "assistant", "content": "<final_answer>(c)</final_answer>"}]

    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=history,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
        metrics={},
    )

    assert result.status == "passed"
    assert result.hard_assertions is not None
    assert result.hard_assertions.expected_answer is True
    assert (tmp_path / "artifacts" / "history.json").exists()
    assert (tmp_path / "artifacts" / "trace.json").exists()


def test_evaluate_task_history_persists_episode_for_failure_evidence(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite = Suite(
        name="s",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "s.json",
    )
    task = TaskSpec(
        id="tool_failure",
        category="single_step",
        description_for_judge="Use contacts.",
        prompt="Use contacts.",
        rubric=[],
        hard_assertions=HardAssertions(required_tools=["bridge_contacts"]),
    )
    episode = {
        "extra": {"llm_calls": 3, "llm_time_ms": 75.0,
                  "cost_usd": 0.0024, "cost_source": "provider_reported"},
        "events": [
            {
                "type": "tool_result",
                "tool_name": "touch_gesture",
                "tool_input": '{"type":"tap"}',
                "duration_ms": 10,
                "is_error": True,
            }
        ]
    }

    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=[
            {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap"}'},
            {"type": "tool_result", "tool_name": "touch_gesture", "content": "failed"},
        ],
        episode=episode,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
    )

    assert result.metrics["failure_event_ref"] == "episode.json#/events/0"
    assert result.metrics["cost_usd"] == 0.0024
    assert result.metrics["cost_source"] == "provider_reported"
    assert result.metrics["llm_calls"] == 3
    assert result.metrics["llm_time_ms"] == 75.0
    assert json.loads((tmp_path / "artifacts" / "episode.json").read_text()) == episode


def test_evaluate_task_history_records_expected_memory_failure_details(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite = Suite(
        name="s",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "s.json",
    )
    task = TaskSpec(
        id="memory_case",
        category="memory",
        description_for_judge="Recall a memory.",
        prompt="What do I prefer?",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=2),
        expected_recalled_memory_ids=["personamem_solo_travel"],
    )
    history = [
        {
            "type": "tool_call",
            "tool_name": "recall_memory",
            "tool_input": "{}",
        },
        {
            "type": "tool_result",
            "tool_name": "recall_memory",
            "content": json.dumps({"results": [{"id": "personamem_campfire_storytelling"}]}),
        },
        {"type": "assistant", "content": "I found a different memory."},
    ]

    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=history,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
        metrics={},
    )

    assert result.status == "failed"
    assert result.hard_assertion_failures[-1].id == "expected_recalled_memory"
    assert result.hard_assertion_failures[-1].requirement == "Must recall memory id(s): personamem_solo_travel."
    assert (
        result.hard_assertion_failures[-1].actual
        == "Missing: personamem_solo_travel. Recalled: personamem_campfire_storytelling."
    )


def test_evaluate_task_history_requires_inline_recall_for_consolidation_ids(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite = Suite(
        name="s",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "s.json",
    )
    task = TaskSpec(
        id="consolidation_recall_case",
        category="memory",
        description_for_judge="Recall the newly consolidated memory.",
        prompt="Recall it.",
        rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=2),
        expected_recalled_memory_ids=["memory-created-by-consolidation"],
        expected_recalled_memory_tool="recall_device_memory",
        expected_recall_from_consolidation=True,
    )
    history = [
        {
            "type": "tool_call",
            "tool_name": "recall_device_memory",
            "tool_input": "{}",
        },
        {
            "type": "tool_result",
            "tool_name": "recall_device_memory",
            "content": "[Large tool result omitted from public history (8406 chars)]",
        },
        {"type": "assistant", "content": "I could not verify the recalled memory."},
    ]

    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=history,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
        metrics={},
        episode={"retrieved_memory_refs": ["memory-created-by-consolidation"]},
    )

    assert result.status == "judge_error"
    assert result.metrics["memory_recall_evidence_source"] == "unavailable"
    assert result.hard_assertions.expected_recalled_memory is None


def _memory_suite_and_task(tmp_path: Path):
    suite = Suite(
        name="persona",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="personamem_case",
        category="memory",
        description_for_judge="Recall the expected memory.",
        prompt="What do I prefer?",
        rubric=[RubricItem(id="uses_memory", check="Uses the memory.")],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=3),
        expected_recalled_memory_ids=["personamem_music_expression"],
    )
    return suite, task


def _compressed_recall_history(episode_id: str = "ep-1"):
    return [
        {
            "type": "tool_call",
            "tool_name": "recall_memory",
            "tool_input": "{}",
            "episode_id": episode_id,
        },
        {
            "type": "tool_result",
            "tool_name": "recall_memory",
            "content": "[Large tool result omitted from public history (8406 chars)]",
            "episode_id": episode_id,
        },
        {
            "type": "assistant",
            "content": "I used the stored preference.",
            "episode_id": episode_id,
        },
    ]


def _compressed_recall_and_device_history(episode_id: str = "ep-1"):
    recall_history = _compressed_recall_history(episode_id)
    return recall_history[:-1] + [
        {
            "type": "tool_call",
            "tool_name": "recall_device_memory",
            "tool_input": "{}",
            "episode_id": episode_id,
        },
        {
            "type": "tool_result",
            "tool_name": "recall_device_memory",
            "content": '{"results":[]}',
            "episode_id": episode_id,
        },
        recall_history[-1],
    ]


def test_compressed_recall_with_episode_continues_to_judge_and_persists_evidence(
    tmp_path: Path,
    monkeypatch,
):
    from runner.runtask import evaluate_task_history

    suite, task = _memory_suite_and_task(tmp_path)
    judge_called = []

    def fake_judge_task(**kwargs):
        judge_called.append(kwargs)
        return JudgeOutput(
            verdicts=[RubricVerdict(id="uses_memory", verdict="yes", reason="used")],
            overall_notes="",
            cache_key="k",
            raw_response="{}",
        )

    monkeypatch.setattr(runtask_mod, "judge_task", fake_judge_task)

    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=_compressed_recall_history(),
        episode={
            "id": "ep-1",
            "retrieved_memory_refs": ["personamem_music_expression"],
        },
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=JudgeConfig(),
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
    )

    assert result.status == "passed"
    assert len(judge_called) == 1
    assert result.metrics["recalled_memory_ids"] == ["personamem_music_expression"]
    assert result.metrics["memory_recall_evidence_source"] == "episode"
    assert result.metrics["expected_recalled_memory_match"] is True
    trace = json.loads((tmp_path / "artifacts" / "trace.json").read_text())
    assert trace["recalled_memory_ids"] == ["personamem_music_expression"]
    assert trace["memory_recall_evidence_source"] == "episode"
    assert trace["expected_recalled_memory_match"] is True


@pytest.mark.parametrize("history,episode,expected_ids,recalled", [
    (_compressed_recall_history, {"id": "ep-1", "retrieved_memory_refs": ["other-memory"]}, None, ["other-memory"]),
    (_compressed_recall_history, {"id": "ep-1"}, None, []),
    (_compressed_recall_and_device_history, {"id": "ep-1", "retrieved_memory_refs": []}, None, []),
    (_compressed_recall_and_device_history, {"id": "ep-1", "retrieved_memory_refs": ["memory-a"]},
     ["memory-a", "memory-b"], ["memory-a"]),
], ids=["unrelated", "missing_refs", "empty_refs_with_device_recall", "partial"])
def test_episode_without_every_expected_memory_is_real_failure(
    tmp_path: Path, history, episode, expected_ids, recalled,
):
    from runner.runtask import evaluate_task_history

    suite, task = _memory_suite_and_task(tmp_path)
    if expected_ids:
        task.expected_recalled_memory_ids = expected_ids
    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=history(),
        episode=episode,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
    )

    assert result.status == "failed"
    assert result.metrics["recalled_memory_ids"] == recalled
    assert result.metrics["memory_recall_evidence_source"] == "episode"
    assert result.metrics["expected_recalled_memory_match"] is False


def test_compressed_recall_without_episode_is_judge_error(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite, task = _memory_suite_and_task(tmp_path)
    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=_compressed_recall_history(),
        episode=None,
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
    )

    assert result.status == "judge_error"
    assert result.hard_assertions.expected_recalled_memory is None
    assert result.metrics["memory_recall_evidence_source"] == "unavailable"
    assert result.metrics["expected_recalled_memory_match"] is None
    trace = json.loads((tmp_path / "artifacts" / "trace.json").read_text())
    assert trace["recalled_memory_ids"] == []
    assert trace["memory_recall_evidence_source"] == "unavailable"
    assert trace["expected_recalled_memory_match"] is None


def test_missing_recall_call_fails_even_when_episode_contains_expected_id(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite, task = _memory_suite_and_task(tmp_path)
    task.hard_assertions.min_tool_calls = 0
    history = [
        {
            "type": "assistant",
            "content": "I recalled personamem_music_expression.",
            "episode_id": "ep-1",
        }
    ]
    result = evaluate_task_history(
        suite=suite,
        task=task,
        history=history,
        episode={"retrieved_memory_refs": ["personamem_music_expression"]},
        attempt=1,
        artifact_dir=tmp_path / "artifacts",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
    )

    assert result.status == "failed"
    assert result.metrics["recalled_memory_ids"] == []
    assert result.metrics["expected_recalled_memory_match"] is False
    assert "No recall_memory call" in result.hard_assertion_failures[-1].actual


class EpisodeClient(FakeClient):
    def __init__(self, *, inline_content, episode=None, episode_error=None):
        super().__init__("done")
        self.inline_content = inline_content
        self.episode = episode
        self.episode_error = episode_error
        self.episode_requests = []

    def chat(self, message, timeout_sec=None, attachments=None, skills=None):
        self.messages.append(message)
        return ChatResponse(
            response="done",
            episode_id="ep/one",
            history=[
                {
                    "type": "tool_call",
                    "tool_name": "recall_memory",
                    "tool_input": "{}",
                    "episode_id": "ep/one",
                },
                {
                    "type": "tool_result",
                    "tool_name": "recall_memory",
                    "content": self.inline_content,
                    "episode_id": "ep/one",
                },
                {"type": "assistant", "content": "done", "episode_id": "ep/one"},
            ],
        )

    def get_episode(self, episode_id):
        self.episode_requests.append(episode_id)
        if self.episode_error is not None:
            raise self.episode_error
        return self.episode


def test_run_one_task_fetches_unique_episode_and_saves_it(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)
    episode = {
        "id": "ep/one",
        "retrieved_memory_refs": ["personamem_music_expression"],
    }
    client = EpisodeClient(
        inline_content="[Large tool result omitted from public history (8406 chars)]",
        episode=episode,
    )

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.status == "skipped"
    assert client.episode_requests == ["ep/one"]
    assert json.loads((tmp_path / "artifacts" / "episode.json").read_text()) == episode
    assert result.metrics["episode_id"] == "ep/one"
    assert result.metrics["memory_recall_evidence_source"] == "episode"


def test_run_one_task_uses_response_episode_with_context_backed_history(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)

    class ContextClient(EpisodeClient):
        def chat(self, *args, **kwargs):
            response = super().chat(*args, **kwargs)
            for message in response.history:
                message.pop("episode_id", None)
            response.episode_id = "ep-current"
            return response

    client = ContextClient(
        inline_content="[Large tool result omitted from public history (8406 chars)]",
        episode={"id": "ep-current", "retrieved_memory_refs": ["personamem_music_expression"]},
    )
    result = run_one_task(
        client, suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )
    assert result.status == "skipped"
    assert client.episode_requests == ["ep-current"]
    assert result.metrics["episode_id"] == "ep-current"


def test_run_one_task_does_not_replace_missing_request_id_with_old_episode(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)

    class UncorrelatedClient(EpisodeClient):
        def chat(self, *args, **kwargs):
            response = super().chat(*args, **kwargs)
            response.episode_id = None
            return response

    client = UncorrelatedClient(inline_content="{}")
    result = run_one_task(
        client, suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )
    assert client.episode_requests == []
    assert not result.metrics.get("episode_id")


def test_run_one_task_correlates_timeout_before_recovery(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)
    events = []

    class TimeoutClient(EpisodeClient):
        def chat(self, *args, **kwargs):
            events.append("chat")
            raise AgentTimeoutError("timed out", request_id="req-running")

        def get_history(self):
            return []

        def chat_episode_id(self, request_id):
            assert request_id == "req-running"
            events.append("correlate")
            return "ep-running"

        def recover_after_timeout(self, **kwargs):
            events.append("recover")
            return True

    client = TimeoutClient(inline_content="", episode={"id": "ep-running"})
    result = run_one_task(
        client, suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )
    # Isolation recovers before starting chat; timeout correlation must happen
    # before the second recovery, which can clear the active request evidence.
    assert events == ["recover", "chat", "correlate", "recover"]
    assert client.episode_requests == ["ep-running"]
    assert result.metrics["episode_id"] == "ep-running"
    assert result.metrics["recovery_succeeded"] is True


def test_run_one_task_complete_inline_result_still_fetches_episode_metrics(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)
    client = EpisodeClient(
        inline_content=json.dumps(
            {"results": [{"id": "personamem_music_expression"}]}
        ),
        episode_error=RuntimeError("episode unavailable"),
    )

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.status == "skipped"
    assert result.metrics["memory_recall_evidence_source"] == "inline"
    assert client.episode_requests == ["ep/one"]
    assert "episode unavailable" in result.metrics["episode_error"]
    assert not (tmp_path / "artifacts" / "episode.json").exists()


def test_run_one_task_without_memory_id_assertion_fetches_episode_metrics(
    tmp_path: Path,
):
    suite, task = _memory_suite_and_task(tmp_path)
    task.expected_recalled_memory_ids = []
    client = EpisodeClient(
        inline_content="[Large tool result omitted from public history (8406 chars)]",
        episode={"id": "ep/one", "retrieved_memory_refs": []},
    )

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.status == "skipped"
    assert client.episode_requests == ["ep/one"]
    assert json.loads((tmp_path / "artifacts" / "episode.json").read_text())["id"] == "ep/one"


def test_run_one_task_merges_authoritative_episode_telemetry(tmp_path: Path):
    suite, task = _memory_suite_and_task(tmp_path)
    task.expected_recalled_memory_ids = []
    client = EpisodeClient(
        inline_content="{}",
        episode={
            "id": "ep/one",
            "extra": {
                "prompt_tokens": 101,
                "completion_tokens": 22,
                "total_tokens": 123,
                "first_token_time_ms": 45,
            },
            "events": [
                {
                    "type": "tool_result",
                    "tool_name": "touch_gesture",
                    "tool_input": '{"type":"tap"}',
                    "duration_ms": 17,
                    "is_error": True,
                }
            ],
        },
    )

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.metrics["input_tokens"] == 101
    assert result.metrics["output_tokens"] == 22
    assert result.metrics["total_tokens"] == 123
    assert result.metrics["time_to_first_token_ms"] == 45
    assert result.metrics["device_execution_ms"] == 17
    assert result.metrics["tool_errors"] == 1
    assert result.status == "skipped"
    assert result.metrics["first_failure_stage"] == "evaluation"
    assert result.metrics["failure_event_ref"] is None


def test_run_one_task_episode_fetch_failure_with_compressed_result_is_judge_error(
    tmp_path: Path,
):
    suite, task = _memory_suite_and_task(tmp_path)
    client = EpisodeClient(
        inline_content="[Large tool result omitted from public history (8406 chars)]",
        episode_error=RuntimeError("episode unavailable"),
    )

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert result.status == "judge_error"
    assert result.metrics["memory_recall_evidence_source"] == "unavailable"
    assert result.metrics["expected_recalled_memory_match"] is None
    assert "episode unavailable" in result.metrics["episode_error"]


def test_run_one_task_applies_suite_prompt_prefix(tmp_path: Path):
    suite = Suite(
        name="persona",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
        prompt_prefix="You must call recall_memory before answering.",
    )
    task = TaskSpec(
        id="personamem_case",
        category="memory",
        description_for_judge="Choose the personalized option.",
        prompt="Choose one option.",
        rubric=[RubricItem(id="chooses_correct", check="Agent chooses correct option.")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
    )
    client = FakeClient("ok")

    result = run_one_task(
        client, suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "skipped"
    assert client.messages == [
        "You must call recall_memory before answering.\n\nChoose one option."
    ]


def test_run_one_task_scores_skill_read_from_the_trace_only(tmp_path: Path):
    """The requested-skill field is gone, so a skill_read observation must come
    from the Agent's own tool calls and never from what the runner asked for."""
    suite = Suite(
        name="phone",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
        trace_observations=[
            TraceObservationSpec(
                id="skill_read_device_operator",
                description="Loaded device-operator skill.",
                skill_name="device-operator",
            )
        ],
    )
    task = TaskSpec(
        id="open_settings",
        category="single_step",
        description_for_judge="Open Settings.",
        prompt="open settings",
        rubric=[RubricItem(id="done", check="Done.")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0),
    )
    client = FakeClient("ok")

    result = run_one_task(
        client,
        suite,
        task,
        1,
        tmp_path / "artifacts",
        None,
        None,
        "run-1",
    )

    assert "active_skills" not in result.metrics
    obs = result.metrics["trace_observations"][0]
    assert obs["id"] == "skill_read_device_operator"
    assert obs["passed"] is False
    assert "No skill_read call" in obs["reason"]


class TimeoutClient(FakeClient):
    def __init__(self):
        super().__init__()
        self.history = [
            {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
            {"type": "tool_result", "content": "{}"},
        ]

    def chat(self, message, timeout_sec=None, attachments=None, skills=None):
        raise AgentTimeoutError("deadline exceeded")

    def get_history(self):
        return self.history


def test_run_one_task_preserves_history_after_timeout(tmp_path: Path):
    suite = Suite(
        name="phone",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="slow_task",
        category="phone",
        description_for_judge="Times out after using a tool.",
        prompt="do something slow",
        rubric=[RubricItem(id="done", check="Done.")],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=4),
    )

    result = run_one_task(
        TimeoutClient(), suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "timeout"
    assert result.metrics["tool_calls"] == 1
    assert result.metrics["recovery_attempted"] is True
    assert result.metrics["recovery_succeeded"] is True
    history = json.loads((tmp_path / "artifacts" / "history.json").read_text())
    assert history[0]["tool_name"] == "screenshot"


def test_run_one_task_excludes_timeout_without_execution_evidence(tmp_path: Path):
    class EmptyTimeoutClient(TimeoutClient):
        def __init__(self):
            super().__init__()
            self.history = []

    suite = Suite(
        name="phone",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="provider_timeout",
        category="phone",
        description_for_judge="Provider times out before execution.",
        prompt="do something",
        rubric=[],
        hard_assertions=HardAssertions(),
    )

    result = run_one_task(
        EmptyTimeoutClient(), suite, task, 1, tmp_path / "artifacts", None, None, "run-1"
    )

    assert result.status == "timeout"
    assert result.metrics["success"] is None
    assert result.metrics["agent_eligible"] is False
    assert result.metrics["failure_class"] == "unknown"


class SummaryHistoryClient(FakeClient):
    """Mimics the current agent: history omits base64 image data and the
    tool_result content is a plain text summary instead."""

    def chat(self, message, timeout_sec=None, attachments=None, skills=None):
        self.messages.append(message)
        return ChatResponse(
            response="done",
            history=[
                {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
                {"type": "tool_result", "tool_name": "screenshot",
                 "content": ("screenshot returned a screenshot observation: "
                             "format=jpeg width=1080 height=2400 size=167770 bytes. "
                             "Image data omitted from text summary.")},
                {"type": "assistant", "content": "done"},
            ],
        )


def test_run_one_task_sends_live_post_screenshot_to_judge(tmp_path: Path, monkeypatch):
    suite = Suite(
        name="phone",
        global_reset={},
        tasks=[],
        sha256="sha",
        source_path=tmp_path / "suite.json",
    )
    task = TaskSpec(
        id="open_settings",
        category="phone",
        description_for_judge="Open the Settings app.",
        prompt="open settings",
        rubric=[RubricItem(id="settings_open", check="Settings app is open.")],
        hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=4),
    )

    captured: dict = {}

    def fake_judge_task(*, post_screenshot, **kwargs):
        captured["post_screenshot"] = post_screenshot
        return JudgeOutput(
            verdicts=[RubricVerdict(id="settings_open", verdict="yes", reason="visible")],
            overall_notes="",
            cache_key="k",
            raw_response="{}",
        )

    monkeypatch.setattr(runtask_mod, "judge_task", fake_judge_task)
    monkeypatch.setattr(runtask_mod, "prepare_task_isolation", lambda *args, **kwargs: None)

    capture_calls = []

    def fake_take_environment_screenshot(
        environment_url,
        out_path,
        benchmark_task_id=None,
    ):
        capture_calls.append((environment_url, out_path.name, benchmark_task_id))
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_bytes(b"jpeg")
        return (1, 1)

    monkeypatch.setattr(
        runtask_mod,
        "take_environment_screenshot",
        fake_take_environment_screenshot,
    )

    result = run_one_task(
        SummaryHistoryClient(), suite, task, 1, tmp_path / "artifacts",
        JudgeConfig(), None, "run-1",
        environment_url="http://127.0.0.1:19090",
        benchmark_task_id="suite.json:open_settings",
    )

    # The judge must receive a real, existing post-screenshot file even though
    # the history carried no embedded image data.
    assert captured["post_screenshot"] is not None
    assert captured["post_screenshot"].exists()
    assert captured["post_screenshot"] == tmp_path / "artifacts" / "post.jpg"
    assert capture_calls == [
        ("http://127.0.0.1:19090", "pre.jpg", "suite.json:open_settings"),
        ("http://127.0.0.1:19090", "post.jpg", "suite.json:open_settings"),
    ]
    assert result.status == "passed"
    assert result.rubric_pass_count == 1


@pytest.mark.parametrize("handoff", [False, True])
def test_episode_answer_does_not_turn_handoff_into_success(tmp_path, handoff):
    suite = Suite(name="phone", global_reset={}, tasks=[], sha256="sha", source_path=tmp_path / "suite.json")
    task = TaskSpec(id="input", category="phone", description_for_judge="Type text", prompt="Type text",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=0, forbidden_tools=["request_user_action"]))
    history = [{"type": "tool_call", "tool_name": "enter_text", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "enter_text", "content": '{"ok":false}', "is_error": True}]
    if handoff:
        history.append({"type": "tool_call", "tool_name": "request_user_action", "tool_input": "{}"})
        history.append({"type": "tool_result", "tool_name": "request_user_action",
            "content": '{"status":"HUMAN_HANDOFF_REQUESTED"}'})
    result = runtask_mod.evaluate_task_history(suite=suite, task=task, attempt=1,
        artifact_dir=tmp_path, judge_cfg=None, judge_cache_dir=None, run_id="run", history=history, timed_out=False,
        pre_screenshot=None, post_screenshot=None,
        episode={"outcome": {"success": True, "final_answer": "Please finish manually" if handoff else "Finished"}})
    assert result.metrics["human_handoff_requested"] == handoff
    assert result.status == ("failed" if handoff else "passed")
    if handoff:
        assert any("forbidden" in f.id for f in result.hard_assertion_failures)
    trace = json.loads((tmp_path / "trace.json").read_text())
    assert trace["tool_results"][0]["is_error"] is True


def test_handoff_is_not_a_global_failure_policy(tmp_path):
    suite = Suite(name="confirmation", global_reset={}, tasks=[], sha256="sha", source_path=tmp_path / "suite.json")
    task = TaskSpec(id="confirm", category="diagnostic", description_for_judge="Request confirmation", prompt="Ask before proceeding",
        rubric=[], hard_assertions=HardAssertions(response_required=False))
    history = [{"type": "tool_call", "tool_name": "request_user_action", "tool_input": "{}"},
        {"type": "tool_result", "tool_name": "request_user_action",
         "content": '{"status":"HUMAN_HANDOFF_REQUESTED"}'}]
    result = runtask_mod.evaluate_task_history(suite=suite, task=task, attempt=1,
        artifact_dir=tmp_path, judge_cfg=None, judge_cache_dir=None, run_id="run", history=history, timed_out=False)
    assert result.metrics["human_handoff_requested"] is True
    assert result.status == "passed"


def _required_tap_task(tmp_path: Path):
    from runner.suite import RequiredToolCallSpec

    suite = Suite(name="s", global_reset={}, tasks=[], sha256="sha", source_path=tmp_path / "s.json")
    task = TaskSpec(
        id="tap", category="perception", description_for_judge="Tap.", prompt="Tap", rubric=[],
        hard_assertions=HardAssertions(min_tool_calls=1, response_required=False, required_tool_calls=[
            RequiredToolCallSpec(tool="touch_gesture", input_contains={
                "type": "tap", "point": {"x": {"$gte": 700, "$lte": 900}}}, first_attempt=True),
        ]),
    )
    # A pixel-coordinate model: history keeps the raw pixels.
    history = [
        {"type": "tool_call", "tool_name": "touch_gesture", "tool_input": '{"type":"tap","point":{"x":985,"y":1222}}'},
        {"type": "tool_result", "tool_name": "touch_gesture", "content": '{"ok": true}'},
    ]
    return suite, task, history


def test_unverifiable_required_calls_are_evaluation_errors_not_agent_failures(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite, task, history = _required_tap_task(tmp_path)
    result = evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1, artifact_dir=tmp_path / "a",
        judge_cfg=None, judge_cache_dir=None, run_id="r", timed_out=False, metrics={}, episode=None,
    )
    assert result.status == "judge_error"
    assert result.metrics["episode_tool_evidence"] == "unavailable"
    assert result.metrics["agent_eligible"] is False
    assert result.metrics["failure_class"] == "evaluation"

    # A raw input that happens to match is not verified either.
    history[0]["tool_input"] = '{"type":"tap","point":{"x":836,"y":478}}'
    result = evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1, artifact_dir=tmp_path / "b",
        judge_cfg=None, judge_cache_dir=None, run_id="r", timed_out=False, metrics={}, episode=None,
    )
    assert result.status == "judge_error"
    assert result.metrics["agent_eligible"] is False

    # Other failed assertions remain agent failures.
    task.hard_assertions.forbidden_tools = ["touch_gesture"]
    result = evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1, artifact_dir=tmp_path / "c",
        judge_cfg=None, judge_cache_dir=None, run_id="r", timed_out=False, metrics={}, episode=None,
    )
    assert result.status == "failed"
    assert result.metrics["failure_class"] == "agent"


@pytest.mark.parametrize("keep_pending_call", [False, True])
def test_timeout_keeps_tool_evidence_from_ahead_of_history(tmp_path, keep_pending_call):
    call = {"type": "tool_call", "tool_name": "shell", "tool_input": '{"command":"device-cli app clipboard read"}'}
    result = {"type": "tool_result", "tool_name": "shell", "content": "ok", "metadata": {
        "device_cli_calls": [{"tool": "bridge_clipboard", "input": {}, "is_error": False}],
    }}
    earlier = [{"type": "tool_call", "tool_name": "skill_read", "tool_input": '{"name":"device-cli"}'},
               {"type": "tool_result", "tool_name": "skill_read", "content": "ok"}]
    history = earlier + ([call] if keep_pending_call else [])
    task = TaskSpec(id="clipboard", category="device", prompt="Read clipboard", description_for_judge="Read clipboard",
                    rubric=[], hard_assertions=HardAssertions(response_required=False,
                        required_tools=["bridge_clipboard"], required_tool_calls=[
                            RequiredToolCallSpec("bridge_clipboard", {"action": "read"}),
                        ]))
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    row = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=history, episode={"events": earlier + [call, result]},
        attempt=1, artifact_dir=tmp_path, judge_cfg=None, judge_cache_dir=None, run_id="test", timed_out=True,
    )
    assert row.status == "timeout"
    assert row.metrics["episode_tool_evidence"] == "applied"
    assert row.metrics["tool_calls"] == 2
    assert [f.id for f in row.hard_assertion_failures] == ["timeout"]
    assert json.loads((tmp_path / "history.json").read_text()) == history


def test_required_calls_use_episode_evidence_when_it_aligns(tmp_path: Path):
    from runner.runtask import evaluate_task_history

    suite, task, history = _required_tap_task(tmp_path)
    episode = {"events": [
        {"type": "visual_coordinate_mapping", "metadata": {
            "tool": "touch_gesture", "normalized_input": {"type": "tap", "point": {"x": 836, "y": 478}}}},
        {"type": "tool_call", "tool_name": "touch_gesture"},
        {"type": "tool_result", "tool_name": "touch_gesture"},
    ]}
    result = evaluate_task_history(
        suite=suite, task=task, history=history, attempt=1, artifact_dir=tmp_path / "a",
        judge_cfg=None, judge_cache_dir=None, run_id="r", timed_out=False, metrics={}, episode=episode,
    )
    assert result.status == "passed"
    assert result.metrics["episode_tool_evidence"] == "applied"


@pytest.mark.parametrize("mode", ["legacy", "cli", "folded", "shell_error", "skipped", "unrecorded", "mixed_shell", "forbidden_action"])
def test_device_action_evidence_reaches_hard_assertions_and_judge(tmp_path, monkeypatch, mode):
    command = 'device-cli tap 100 200 && device-cli type "send café\ntext"'
    tap = {"type": "tap", "point": {"x": 100, "y": 200}}
    text = {"text": "send café\ntext"}
    calls = [("touch_gesture", tap), ("enter_text", text)] if mode == "legacy" else [
        ("shell", {"command": command + ("; pwd" if mode == "mixed_shell" else "")})
    ]
    history, events = [], []
    for tool, args in calls:
        call = {"type": "tool_call", "tool_name": tool, "tool_input": json.dumps(args)}
        result = {"type": "tool_result", "tool_name": tool, "content": "ok"}
        history.extend([call, result])
        events.extend([call, {**result, "duration_ms": 20}])
    if mode not in {"legacy", "unrecorded"}:
        nested = [{"tool": "touch_gesture", "input": tap, "is_error": mode == "skipped", "duration_ms": 3}]
        if mode != "skipped":
            nested.append({"tool": "enter_text", "input": text, "is_error": False, "duration_ms": 7})
        else:
            nested[0]["not_dispatched"] = True
        if mode in {"skipped", "shell_error"}:
            events[-1]["is_error"] = True
        events[-1]["metadata"] = {"device_cli_calls": nested}
        history.append({"type": "state", "content": "Device CLI screenshot sheet.",
                        "attachments": [{"kind": "image"}]})
    if mode == "folded":
        events.append({"type": "conact_fold", "tool_name": "fold_subtask"})
        history = [{"type": "state", "content": "Subtask memory", "attachments": [{"kind": "image"}]}]
    history.append({"type": "assistant", "content": "Done"})
    task = TaskSpec(
        id="task", category="device", prompt="Tap, then enter text", description_for_judge="Tap then type",
        hard_assertions=HardAssertions(
            min_tool_calls=2 if mode == "folded" else 0,
            max_tool_calls=2 if mode == "legacy" else 1,
            forbidden_tools=["shell", "enter_text"] if mode == "forbidden_action" else ["shell"],
            allow_device_cli=True,
            prohibited_actions=["send"],
            required_tools=["touch_gesture"],
            required_tool_calls=[RequiredToolCallSpec("touch_gesture", tap, first_attempt=True),
                                 RequiredToolCallSpec("enter_text", text)],
        ),
        rubric=[RubricItem("text", "Text was entered")],
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    judged = []

    def judge(**kwargs):
        judged.append(kwargs["trace"])
        return JudgeOutput([RubricVerdict("text", "yes", "Entered")], "", "key", "")

    monkeypatch.setattr(runtask_mod, "judge_task", judge)
    result = runtask_mod.evaluate_task_history(
        suite=suite, task=task, history=history, episode={"events": events}, attempt=1,
        artifact_dir=tmp_path, judge_cfg=JudgeConfig(), judge_cache_dir=None, run_id="test", timed_out=False,
    )
    assert result.metrics["tool_calls"] == len(calls)
    assert result.metrics["device_actions"] == (0 if mode in {"skipped", "unrecorded"} else 2)
    assert result.hard_assertions.forbidden_tools == (mode != "forbidden_action")
    assert result.hard_assertions.required_tool_calls == (mode not in {"skipped", "unrecorded"})
    assert result.hard_assertions.prohibited_actions == (mode not in {"unrecorded", "mixed_shell"})
    assert result.status == ("passed" if mode in {"legacy", "cli", "folded", "shell_error"} else "failed")
    if mode in {"cli", "folded", "shell_error"}:
        assert judged[0]["tool_calls"][0]["device_cli_calls"][1]["input"] == text
        assert len(judged[0]["tool_results"]) == 1
        assert result.metrics["device_execution_ms"] == 10  # not the whole shell
        assert result.metrics["screenshots_taken"] == (0 if mode == "folded" else 1)
    if mode == "skipped":
        assert result.metrics["first_failure_stage"] == "device_execution"
        assert result.metrics["device_execution_ms"] == 0


def test_run_one_task_waits_for_delegated_worker_and_captures_post_state_after(tmp_path, monkeypatch):
    from runner.agent_client import ChatResponse

    order = []

    class DelegatingClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): order.append("clear")
        def chat(self, prompt, timeout_sec=None, attachments=None):
            order.append("chat")
            return ChatResponse(
                response="I'm on it.",
                history=[
                    {"type": "user", "content": prompt},
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": prompt})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-99", "status": "queued"})},
                    {"type": "assistant", "content": "I'm on it."},
                ],
                episode_id="ep-fg-99",
            )
        def wait_for_agent_tasks(self, task_ids, timeout_sec=60):
            order.append(("wait_tasks", list(task_ids)))
            return [{"task": {"id": "task-99", "status": "completed", "result": "Clipboard is Maple 42"}, "timeline": {"steps": []}}]
        def get_episode(self, ep_id):
            assert ep_id == "ep-fg-99"
            return {
                "id": "ep-fg-99",
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Read clipboard"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-99", "status": "queued"})},
                ],
                "extra": {"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25, "llm_calls": 1, "llm_time_ms": 100},
            }
        def fetch_task_episodes(self, task_id, wait_sec=3.0):
            order.append(("fetch_episodes", task_id))
            return [{
                "id": "ep-w-99",
                "task_id": "task-99",
                "events": [
                    {"type": "tool_call", "tool_name": "bridge_clipboard", "tool_input": json.dumps({"action": "read"})},
                    {"type": "tool_result", "tool_name": "bridge_clipboard", "content": json.dumps({"ok": True, "text": "Maple 42"}), "duration_ms": 30},
                ],
                "outcome": {"success": True, "final_answer": "Clipboard is Maple 42"},
                "extra": {"prompt_tokens": 80, "completion_tokens": 15, "total_tokens": 95, "llm_calls": 2, "llm_time_ms": 250},
            }]

    import runner.recovery as recovery_mod

    monkeypatch.setattr(recovery_mod, "call_environment_setup", lambda *a, **kw: {"ok": True})
    monkeypatch.setattr(runtask_mod, "take_environment_screenshot", lambda url, path, benchmark_task_id=None: (order.append(("shot", path.name)), path.write_bytes(b"img")))
    task = TaskSpec(
        id="delegated_clip", category="single_step", prompt="Read clipboard", description_for_judge="Read clipboard",
        rubric=[],
        hard_assertions=HardAssertions(
            min_tool_calls=1, max_tool_calls=1,
            required_tools=["bridge_clipboard"],
            required_tool_calls=[RequiredToolCallSpec("bridge_clipboard", {"action": "read"})],
        ),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        DelegatingClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1", environment_url="http://env",
    )
    assert result.status == "passed"
    assert order == [
        "clear",
        ("shot", "pre.jpg"),
        "chat",
        ("wait_tasks", ["task-99"]),
        ("fetch_episodes", "task-99"),
        ("shot", "post.jpg"),
    ]
    assert result.metrics["delegated_task_ids"] == ["task-99"]
    assert result.metrics["delegated_episode_ids"] == ["ep-w-99"]
    assert result.metrics["total_tokens"] == 120
    assert result.metrics["llm_calls"] == 3
    assert (tmp_path / "art" / "agent_tasks.json").exists()
    assert (tmp_path / "art" / "episodes.json").exists()
    trace_saved = json.loads((tmp_path / "art" / "trace.json").read_text(encoding="utf-8"))
    assert trace_saved["final_response"] == "Clipboard is Maple 42"


def test_run_one_task_routes_worker_execution_target_to_worker_chat(tmp_path):
    from runner.agent_client import ChatResponse

    called = []

    class WorkerTargetClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def chat(self, *args, **kwargs): raise AssertionError("should not call user-agent chat")
        def worker_chat(self, prompt, timeout_sec=None, attachments=None):
            called.append(prompt)
            return ChatResponse(
                response="<final_answer>(b)</final_answer>",
                history=[
                    {"type": "tool_call", "tool_name": "recall_device_memory", "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": "recall_device_memory", "content": json.dumps({"results": [{"id": "devmem_1"}]})},
                    {"type": "assistant", "content": "<final_answer>(b)</final_answer>"},
                ],
                episode_id="ep-direct",
            )
        def get_episode(self, ep_id):
            return {"id": ep_id, "events": [{"type": "tool_result", "tool_name": "recall_device_memory", "content": json.dumps({"results": [{"id": "devmem_1"}]})}]}

    task = TaskSpec(
        id="device_mem_quiz", category="memory", prompt="Choose (b)", description_for_judge="Quiz",
        rubric=[], expected_answer="(b)", answer_format="option_letter",
        expected_recalled_memory_ids=["devmem_1"], expected_recalled_memory_tool="recall_device_memory",
        execution_target="worker",
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=3, required_tool_calls=[RequiredToolCallSpec("recall_device_memory")]),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        WorkerTargetClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert called == ["Choose (b)"]
    assert result.status == "passed"
    assert result.metrics["execution_target"] == "worker"


def test_run_one_task_notification_consolidation_populates_dynamic_expected_recall_ids(tmp_path):
    from runner.agent_client import ChatResponse

    dynamic_id = "tmp_notification_a1b2c3d4e5f6"

    class NotificationClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def seed_notification(self, events, timeout=90): return {"context_ids": ["1"]}
        def process_notification_memory(self, timeout=90): return {"memory_cursor": "1", "memory_ids": [dynamic_id]}
        def chat(self, prompt, timeout_sec=None, attachments=None):
            return ChatResponse(
                response="Package arrives tomorrow.",
                history=[
                    {"type": "tool_call", "tool_name": "recall_memory", "tool_input": json.dumps({"tags": ["notification"]})},
                    {"type": "tool_result", "tool_name": "recall_memory", "content": json.dumps({"results": [{"id": dynamic_id, "memory_scope": "temporary"}]})},
                    {"type": "assistant", "content": "Package arrives tomorrow."},
                ],
                episode_id="ep-notif",
            )
        def get_episode(self, ep_id):
            return {"id": ep_id, "events": [{"type": "tool_result", "tool_name": "recall_memory", "content": json.dumps({"results": [{"id": dynamic_id}]})}]}

    task = TaskSpec(
        id="notif_dynamic", category="memory", prompt="When does package arrive?", description_for_judge="Recall",
        rubric=[], expected_recall_from_consolidation=True,
        setup={"type": "seed_notification", "consolidate": True, "expected_memory_count": 1, "events": [{"title": "Pkg", "message": "Tomorrow"}]},
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=3, required_tools=["recall_memory"], required_tool_calls=[RequiredToolCallSpec("recall_memory")]),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        NotificationClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "passed"
    assert result.metrics["expected_recalled_memory_ids"] == [dynamic_id]
    assert result.metrics["expected_recalled_memory_match"] is True


def test_run_one_task_delegated_worker_timeout_recovers_and_keeps_partial_worker_trace(tmp_path):
    from runner.agent_client import AgentTimeoutError, ChatResponse

    recovered = []

    class TimingOutDelegatedClient:
        def health(self): return True
        def clear_history(self, timeout=30): pass
        def recover_after_timeout(self, timeout_sec=90, poll_sec=3.0):
            recovered.append(timeout_sec)
            return True
        def chat(self, prompt, timeout_sec=None, attachments=None):
            return ChatResponse(
                response="I'm on it.",
                history=[
                    {"type": "user", "content": prompt},
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": prompt})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-slow", "status": "queued"})},
                    {"type": "assistant", "content": "I'm on it."},
                ],
                episode_id="ep-fg-slow",
            )
        def wait_for_agent_tasks(self, task_ids, timeout_sec=60):
            exc = AgentTimeoutError("worker timed out")
            exc.task_ids = list(task_ids)
            exc.task_snapshots = [{"task": {"id": "task-slow", "status": "cancelling"}, "timeline": {"steps": []}}]
            raise exc
        def get_episode(self, ep_id):
            return {
                "id": ep_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Scroll"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-slow", "status": "queued"})},
                ],
            }
        def fetch_task_episodes(self, task_id, wait_sec=1.0):
            return [{
                "id": "ep-w-slow",
                "task_id": "task-slow",
                "events": [
                    {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": "screenshot", "content": "ok"},
                ],
            }]

    task = TaskSpec(
        id="slow_scroll", category="single_step", prompt="Scroll", description_for_judge="Scroll",
        rubric=[],
        hard_assertions=HardAssertions(
            min_tool_calls=1, must_complete_within_sec=30,
            required_tool_calls=[RequiredToolCallSpec("touch_gesture")],
        ),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        TimingOutDelegatedClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "timeout"
    assert result.metrics["recovery_attempted"] is True
    assert result.metrics["recovery_succeeded"] is True
    assert len(recovered) == 2  # initial prepare_task_isolation + timeout recovery
    trace_saved = json.loads((tmp_path / "art" / "trace.json").read_text(encoding="utf-8"))
    assert [tc["tool"] for tc in trace_saved["tool_calls"]] == ["create_agent_task", "screenshot"]
    assert trace_saved["final_response"] == ""


@pytest.mark.parametrize("worker_status", ["failed", "cancelled"])
def test_run_one_task_marks_failed_or_cancelled_delegated_worker_as_failed(tmp_path, worker_status):
    from runner.agent_client import ChatResponse

    class FailingWorkerClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def chat(self, prompt, timeout_sec=None, attachments=None):
            return ChatResponse(
                response="I'm on it.",
                history=[
                    {"type": "user", "content": prompt},
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": prompt})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-err", "status": "queued"})},
                    {"type": "assistant", "content": "I'm on it."},
                ],
                episode_id="ep-fg-err",
            )
        def wait_for_agent_tasks(self, task_ids, timeout_sec=60):
            return [{"task": {"id": "task-err", "status": worker_status, "error": "upstream 502"}, "timeline": {"steps": []}}]
        def get_episode(self, ep_id):
            return {
                "id": ep_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Read clipboard"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-err", "status": "queued"})},
                ],
            }
        def fetch_task_episodes(self, task_id, wait_sec=3.0):
            return [{
                "id": "ep-w-err",
                "task_id": "task-err",
                "events": [
                    {"type": "tool_call", "tool_name": "bridge_clipboard", "tool_input": json.dumps({"action": "read"})},
                    {"type": "tool_result", "tool_name": "bridge_clipboard", "content": json.dumps({"ok": True, "text": "Maple"})},
                ],
            }]

    task = TaskSpec(
        id="delegated_fail", category="single_step", prompt="Read clipboard", description_for_judge="Read clipboard",
        rubric=[],
        hard_assertions=HardAssertions(
            min_tool_calls=1, max_tool_calls=2,
            required_tools=["bridge_clipboard"],
            required_tool_calls=[RequiredToolCallSpec("bridge_clipboard", {"action": "read"})],
        ),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        FailingWorkerClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "failed"
    assert worker_status in str(result.metrics.get("agent_error") or "")
    assert result.metrics["delegated_task_ids"] == ["task-err"]
    assert result.metrics["delegated_episode_ids"] == ["ep-w-err"]
    assert (tmp_path / "art" / "agent_tasks.json").exists()
    assert (tmp_path / "art" / "episodes.json").exists()
    trace_saved = json.loads((tmp_path / "art" / "trace.json").read_text(encoding="utf-8"))
    assert [tc["tool"] for tc in trace_saved["tool_calls"]] == ["create_agent_task", "bridge_clipboard"]


def test_run_one_task_foreground_timeout_collects_request_correlated_delegated_worker_episodes(tmp_path):
    from runner.agent_client import AgentTimeoutError

    fetched: list[str] = []

    class ForegroundTimeoutDelegatingClient:
        def __init__(self):
            self.history_cleared = False
            self._pending_agent_task_ids: set[str] = set()
        def health(self): return True
        def clear_history(self, timeout=30): self.history_cleared = True
        def recover_after_timeout(self, timeout_sec=90, poll_sec=3.0):
            self.history_cleared = True
            return True
        def chat(self, prompt, timeout_sec=None, attachments=None):
            self.history_cleared = False
            exc = AgentTimeoutError("foreground chat timed out")
            exc.request_id = "req-current"
            raise exc
        def chat_episode_id(self, request_id):
            return "ep-fg-timeout" if request_id == "req-current" else None
        def chat_result_messages(self, request_id):
            if request_id != "req-current":
                return []
            return [
                {"type": "tool_call", "request_id": "req-current", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Current"})},
                {"type": "tool_result", "request_id": "req-current", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-live", "status": "queued"})},
            ]
        def get_history(self):
            if self.history_cleared:
                return []
            # Production /api/history uses synthetic context-* IDs and omits episode_id.
            return [
                {"type": "tool_call", "request_id": "context-1", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Old"})},
                {"type": "tool_result", "request_id": "context-1", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-stale", "status": "queued"})},
                {"type": "tool_call", "request_id": "context-2", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Current"})},
                {"type": "tool_result", "request_id": "context-2", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-live", "status": "queued"})},
            ]
        def get_episode(self, ep_id):
            return {
                "id": ep_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Current"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-live", "status": "queued"})},
                ],
            }
        def fetch_task_episodes(self, task_id, wait_sec=1.0):
            fetched.append(task_id)
            return [{
                "id": "ep-w-live",
                "task_id": task_id,
                "events": [
                    {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": "screenshot", "content": "ok"},
                ],
            }]

    client = ForegroundTimeoutDelegatingClient()
    task = TaskSpec(
        id="fg_timeout_delegated", category="single_step", prompt="Current", description_for_judge="Current",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=1, must_complete_within_sec=30),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        client, suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "timeout"
    assert fetched == ["task-live"]
    assert "task-live" in client._pending_agent_task_ids
    assert result.metrics["delegated_task_ids"] == ["task-live"]
    assert result.metrics["delegated_episode_ids"] == ["ep-w-live"]
    trace_saved = json.loads((tmp_path / "art" / "trace.json").read_text(encoding="utf-8"))
    assert "screenshot" in [tc["tool"] for tc in trace_saved["tool_calls"]]


def test_run_one_task_waits_for_worker_discovered_only_in_foreground_episode(tmp_path):
    from runner.agent_client import ChatResponse

    waited: list[list[str]] = []

    class EpisodeOnlyDispatchClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def chat(self, prompt, timeout_sec=None, attachments=None):
            # Foreground public history omits the create_agent_task tool result.
            return ChatResponse(
                response="I'm on it.",
                history=[{"type": "user", "content": prompt}, {"type": "assistant", "content": "I'm on it."}],
                episode_id="ep-fg-only",
            )
        def get_episode(self, ep_id):
            return {
                "id": ep_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Check"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-ep-only", "status": "queued"})},
                ],
            }
        def wait_for_agent_tasks(self, task_ids, timeout_sec=60):
            waited.append(list(task_ids))
            return [{"task": {"id": "task-ep-only", "status": "failed", "error": "worker crashed"}, "timeline": {"steps": []}}]
        def fetch_task_episodes(self, task_id, wait_sec=3.0):
            return [{
                "id": "ep-w-only",
                "task_id": task_id,
                "events": [
                    {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": "screenshot", "content": "ok"},
                ],
            }]

    task = TaskSpec(
        id="ep_only_worker", category="single_step", prompt="Check", description_for_judge="Check",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=1, required_tools=["screenshot"]),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        EpisodeOnlyDispatchClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert waited == [["task-ep-only"]]
    assert result.status == "failed"
    assert "worker crashed" in str(result.metrics.get("agent_error") or "")


@pytest.mark.parametrize("recall_tool, expected_id", [
    ("recall_device_memory", "devmem_ep_1"),
    ("recall_memory", "tmp_notif_1"),
])
def test_run_one_task_selects_episode_or_notification_consolidation_matching_recall_tool(
    tmp_path, recall_tool, expected_id
):
    from runner.agent_client import ChatResponse

    class DualConsolidationClient:
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def seed_episode(self, ep, timeout=90): return {"id": ep["id"]}
        def process_episode_memory(self, ep_id, timeout=90): return {"episode_id": ep_id, "status": "done", "memory_ids": ["devmem_ep_1"]}
        def seed_notification(self, events, timeout=90): return {"context_ids": ["1"]}
        def process_notification_memory(self, timeout=90): return {"memory_cursor": "1", "memory_ids": ["tmp_notif_1"]}
        def _reply(self):
            return ChatResponse(
                response="ok",
                history=[
                    {"type": "tool_call", "tool_name": recall_tool, "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": recall_tool, "content": json.dumps({"results": [{"id": expected_id}]})},
                    {"type": "assistant", "content": "ok"},
                ],
                episode_id="ep-dual",
            )
        def chat(self, prompt, timeout_sec=None, attachments=None): return self._reply()
        def worker_chat(self, prompt, timeout_sec=None, attachments=None): return self._reply()
        def get_episode(self, ep_id):
            return {"id": ep_id, "events": [{"type": "tool_result", "tool_name": recall_tool, "content": json.dumps({"results": [{"id": expected_id}]})}]}

    task = TaskSpec(
        id="dual_consolidation", category="memory", prompt="Recall memory", description_for_judge="Recall",
        rubric=[], expected_recall_from_consolidation=True,
        expected_recalled_memory_tool=recall_tool,
        execution_target="worker" if recall_tool == "recall_device_memory" else "user_agent",
        setup=[
            {"type": "seed_episode", "episode": {"id": "ep_1", "user_goal": "g", "events": []}, "consolidate": True},
            {"type": "seed_notification", "events": [{"title": "T", "message": "M"}], "consolidate": True, "expected_memory_count": 1},
        ],
        hard_assertions=HardAssertions(min_tool_calls=1, required_tools=[recall_tool]),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        DualConsolidationClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "passed"
    assert result.metrics["expected_recalled_memory_ids"] == [expected_id]


def test_run_one_task_incomplete_worker_episodes_prevent_false_pass_on_max_tool_calls(tmp_path):
    from runner.agent_client import ChatResponse

    class IncompleteWorkerClient:
        def __init__(self):
            self._incomplete_episode_task_ids = {"task-inc"}
        def health(self): return True
        def recover_after_timeout(self, timeout_sec=30, poll_sec=3.0): return True
        def clear_history(self, timeout=30): pass
        def chat(self, prompt, timeout_sec=None, attachments=None):
            return ChatResponse(
                response="I'm on it.",
                history=[
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": prompt})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-inc", "status": "queued"})},
                    {"type": "assistant", "content": "I'm on it."},
                ],
                episode_id="ep-fg-inc",
            )
        def wait_for_agent_tasks(self, task_ids, timeout_sec=60):
            return [{"task": {"id": "task-inc", "status": "completed", "result": "Done"}, "timeline": {"steps": []}}]
        def get_episode(self, ep_id):
            return {
                "id": ep_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Do work"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-inc", "status": "queued"})},
                ],
            }
        def fetch_task_episodes(self, task_id, wait_sec=3.0):
            return [{
                "id": "ep-w-1",
                "task_id": task_id,
                "status": "active",
                "events": [
                    {"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"},
                    {"type": "tool_result", "tool_name": "screenshot", "content": "ok"},
                ],
            }]

    # Observed calls fit max_tool_calls=1, but missing Worker episodes could exceed it -> judge_error & blocked from rejudge.
    import dataclasses as dc
    from runner.rejudge import execution_gate_blocks_rejudge

    task_within = TaskSpec(
        id="inc_within", category="single_step", prompt="Do work", description_for_judge="Work",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=1),
    )
    suite = Suite(name="test", tasks=[task_within], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    res_within = runtask_mod.run_one_task(
        IncompleteWorkerClient(), suite, task_within, attempt=1, artifact_dir=tmp_path / "art1",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert res_within.status == "judge_error"
    assert res_within.hard_assertions.max_tool_calls is None
    assert res_within.metrics["events_incomplete"] is True
    assert res_within.metrics["device_execution_ms"] is None
    assert res_within.metrics["tool_errors"] is None
    assert res_within.metrics["device_actions"] is None
    assert execution_gate_blocks_rejudge(dc.asdict(res_within)) is True
    # Ordinary judge errors without incomplete evidence stay rejudgeable.
    assert execution_gate_blocks_rejudge({"status": "judge_error", "metrics": {"judge_error": "HTTP 520"}}) is False

    # Missing BOTH foreground and Worker episodes must still mark events_incomplete and avoid scoring.
    res_no_episodes = runtask_mod.evaluate_task_history(
        suite=suite,
        task=task_within,
        history=[{"type": "assistant", "content": "Done"}],
        attempt=1,
        artifact_dir=tmp_path / "art_no_ep",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
        metrics={"delegated_task_ids": ["task-missing-all"]},
        episode=None,
    )
    assert res_no_episodes.status == "judge_error"
    assert res_no_episodes.metrics["events_incomplete"] is True
    assert res_no_episodes.metrics["device_execution_ms"] is None
    assert res_no_episodes.metrics["tool_errors"] is None
    assert res_no_episodes.metrics["device_actions"] is None

    # Precondition judge_error early return must also persist events_incomplete and block rejudge.
    from runner.suite import RubricItem
    task_precond = TaskSpec(
        id="inc_precond", category="single_step", prompt="Do work", description_for_judge="Work",
        rubric=[RubricItem(id="pre", check="Home screen visible", scope="precondition")],
        hard_assertions=HardAssertions(min_tool_calls=1, max_tool_calls=1),
    )
    res_precond = runtask_mod.evaluate_task_history(
        suite=suite,
        task=task_precond,
        history=[{"type": "tool_call", "tool_name": "screenshot", "tool_input": "{}"}, {"type": "tool_result", "tool_name": "screenshot", "content": "ok"}, {"type": "assistant", "content": "Done"}],
        attempt=1,
        artifact_dir=tmp_path / "art_precond",
        judge_cfg=None,
        judge_cache_dir=None,
        run_id="run-1",
        timed_out=False,
        episode={"id": "ep-inc", "events": [], "events_incomplete": True},
    )
    assert res_precond.metrics["events_incomplete"] is True
    assert execution_gate_blocks_rejudge(dc.asdict(res_precond)) is True

    # Missing positive evidence (min_tool_calls / required_tools) must also be judge_error, not an Agent failure.
    task_missing_pos = TaskSpec(
        id="inc_missing_pos", category="single_step", prompt="Do work", description_for_judge="Work",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=2, max_tool_calls=5, required_tools=["shell"]),
    )
    res_missing = runtask_mod.run_one_task(
        IncompleteWorkerClient(), suite, task_missing_pos, attempt=1, artifact_dir=tmp_path / "art_pos",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert res_missing.status == "judge_error"
    assert res_missing.hard_assertions.min_tool_calls is None
    assert res_missing.hard_assertions.required_tools is None
    assert res_missing.hard_assertion_failures == []
    assert res_missing.metrics["events_incomplete"] is True

    # Observed calls ALREADY violate max_tool_calls=0 -> keep failed violation,
    # while still clearing unverified required_tools failure from the partial trace.
    task_over = TaskSpec(
        id="inc_over", category="single_step", prompt="Do work", description_for_judge="Work",
        rubric=[], hard_assertions=HardAssertions(min_tool_calls=0, max_tool_calls=0, required_tools=["shell"]),
    )
    res_over = runtask_mod.run_one_task(
        IncompleteWorkerClient(), suite, task_over, attempt=1, artifact_dir=tmp_path / "art2",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert res_over.status == "failed"
    assert res_over.hard_assertions.max_tool_calls is False
    assert res_over.hard_assertions.required_tools is None
    assert [f.id for f in res_over.hard_assertion_failures] == ["max_tool_calls"]


def test_run_one_task_recovers_delegated_worker_after_result_read_connection_error(tmp_path):
    from runner.agent_client import AgentRequestError, ChatResponse

    recoveries: list[int] = []

    class ConnDropClient:
        def __init__(self):
            self._pending_chat_request_ids: set[str] = set()
            self._pending_agent_task_ids: set[str] = set()
        def health(self): return True
        def clear_history(self, timeout=30): pass
        def recover_after_timeout(self, timeout_sec=90, poll_sec=3.0):
            recoveries.append(timeout_sec)
            self._pending_chat_request_ids.clear()
            self._pending_agent_task_ids.clear()
            return True
        def chat(self, prompt, timeout_sec=None, attachments=None):
            self._pending_chat_request_ids.add("req-drop")
            raise AgentRequestError("connection reset", request_id="req-drop")
        def chat_result_messages(self, request_id):
            return [
                {"type": "tool_result", "request_id": request_id, "tool_name": "create_agent_task", "content": json.dumps({"id": "task-live-drop", "status": "queued"})},
            ]
        def chat_episode_id(self, request_id): return None
        def get_history(self): return []
        def fetch_task_episodes(self, task_id, wait_sec=3.0): return []

    task = TaskSpec(
        id="conn_drop", category="single_step", prompt="Tap", description_for_judge="Tap",
        rubric=[], hard_assertions=HardAssertions(),
    )
    suite = Suite(name="test", tasks=[task], global_reset={}, sha256="sha", source_path=tmp_path / "suite.json")
    result = runtask_mod.run_one_task(
        ConnDropClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert result.status == "failed"
    assert "connection reset" in str(result.metrics.get("agent_error") or "")
    assert result.metrics["recovery_attempted"] is True
    assert result.metrics["recovery_succeeded"] is True
    assert len(recoveries) == 2  # initial isolation + error recovery

    # Episode-only delegated task wait failure must also trigger pending-work recovery.
    ep_recoveries: list[int] = []

    class EpisodeWaitFailClient:
        def __init__(self):
            self._pending_chat_request_ids: set[str] = set()
            self._pending_agent_task_ids: set[str] = set()
        def health(self): return True
        def clear_history(self, timeout=30): pass
        def recover_after_timeout(self, timeout_sec=90, poll_sec=3.0):
            ep_recoveries.append(timeout_sec)
            self._pending_agent_task_ids.clear()
            return True
        def chat(self, prompt, timeout_sec=None, attachments=None):
            return ChatResponse(response="I'm on it.", history=[], episode_id="ep-fg-waitfail")
        def get_episode(self, episode_id):
            return {
                "id": episode_id,
                "events": [
                    {"type": "tool_call", "tool_name": "create_agent_task", "tool_input": json.dumps({"task": "Tap"})},
                    {"type": "tool_result", "tool_name": "create_agent_task", "content": json.dumps({"id": "task-ep-fail", "status": "queued"})},
                ],
            }
        def wait_for_agent_tasks(self, task_ids, timeout_sec=90):
            self._pending_agent_task_ids.update(task_ids)
            raise AgentRequestError("HTTP 400", status_code=400)
        def fetch_task_episodes(self, task_id, wait_sec=3.0): return []

    ep_res = runtask_mod.run_one_task(
        EpisodeWaitFailClient(), suite, task, attempt=1, artifact_dir=tmp_path / "art_ep_fail",
        judge_cfg=None, judge_cache_dir=None, run_id="run-1",
    )
    assert ep_res.status == "failed"
    assert ep_res.metrics["recovery_attempted"] is True
    assert ep_res.metrics["recovery_succeeded"] is True
    assert len(ep_recoveries) == 2  # initial isolation + episode-wait error recovery
