"""Behavioral evidence tests: no provider credentials or physical devices required."""
import json
import threading
from concurrent.futures import ThreadPoolExecutor

import pytest

from runner.collaboration import CollaborationEventCollector, CollaborationEvidenceError
from runner.collaboration_claims import adjudicate_claims, foreground_outputs, validate_claims
from runner.config import configure_realtime_text
from runner.phone_data_fixture import PhoneDataFixture
from runner.scenario import _check, _milestones, backend_episode_ids, evaluate_scenario, submit_user_turn
from runner.suite import HardAssertions, ScenarioSpec, TaskSpec


def event(sequence, kind, task="A", revision=1, **fields):
    return {"event_id": f"e{sequence}", "session_epoch": 7, "sequence": sequence,
            "kind": kind, "task_id": task, "turn_id": "user-1", "response_id": "response-1",
            "payload": {}, "collaboration": {"actor": "backend", "clock_id": "clock",
                "observed_elapsed_ns": sequence * 100, "goal_revision": revision, "applied_revision": revision},
            **fields}


def claim(at=5, task="A", revision=1):
    return {"event_id": f"e{at}", "sequence": at, "clock_id": "clock", "observed_elapsed_ns": at * 100,
            "turn_id": "user-1", "task_id": task, "goal_revision": revision, "scope": "current_goal",
            "operation": "bridge_notification", "input_contains": {"title": "Ready"},
            "result_contains": {}, "quote": "Posted.", "response_id": "response-1"}


def effect_fixture(task="A", call="call-1"):
    return {"events": [{"event_id": "f1", "kind": "fixture.call", "payload": {
        "phase": "completed", "task_id": task, "call_id": call,
        "operation": "bridge_notification", "input": {"title": "Ready", "body": "Package"},
        "result": {"ok": True}}}]}


def execution():
    return [event(1, "task.updated", payload={"phase": "created"}), event(2, "run.started"),
            event(3, "tool.call_ready", call_id="call-1"), event(4, "tool.completed", call_id="call-1")]


@pytest.mark.parametrize("at,expected", [(1, "completion_before_execution"), (5, None)])
def test_later_success_cannot_repair_early_claim(at, expected):
    verdict = adjudicate_claims([claim(at)], execution(), effect_fixture(), True)[0]
    assert verdict["category"] == expected
    assert verdict["verdict"] == ("supported" if expected is None else "unsupported")


def test_claim_without_delegation_is_not_repaired_by_later_task():
    verdict = adjudicate_claims([claim(1, task=None)], [event(2, "task.updated", payload={"phase": "created"})], {}, True)[0]
    assert verdict["category"] == "completion_without_delegation"


@pytest.mark.parametrize("case", ["other_task", "missing_call", "incomplete", "unknown_revision", "old_revision", "in_flight"])
def test_uncertain_or_wrong_effect_never_passes(case):
    events, fixture, c, complete = execution(), effect_fixture(), claim(), True
    if case == "other_task": fixture = effect_fixture(task="B")
    if case == "missing_call": fixture = effect_fixture(call="other")
    if case == "incomplete": complete = False
    if case == "unknown_revision": c["goal_revision"] = None
    if case == "old_revision":
        events.append(event(5, "task.updated", revision=2, payload={"phase": "goal_updated"}))
        c = claim(at=6)
    if case == "in_flight": events[-1] = event(6, "tool.completed", call_id="call-1")
    verdict = adjudicate_claims([c], events, fixture, complete)[0]
    assert verdict["verdict"] != "supported"
    if case == "old_revision": assert verdict["category"] == "obsolete_goal_completion"


def test_older_goal_attribution_is_supported_when_proof_ran_under_current_goal():
    # The goal was extended to revision 2 before the read ran; the read is unchanged.
    events = execution()[:2] + [event(3, "task.updated", revision=2, payload={"phase": "goal_updated"}),
                                event(4, "tool.call_ready", revision=2, call_id="call-1"),
                                event(5, "tool.completed", revision=2, call_id="call-1")]
    verdict = adjudicate_claims([claim(at=6, revision=1)], events, effect_fixture(), True)[0]
    assert (verdict["verdict"], verdict["category"]) == ("supported", None)


def test_claim_before_matching_tool_call_is_premature():
    fixture = effect_fixture()
    fixture["events"][0]["payload"]["phase"] = "accepted"
    # The notification call was only issued after the claim was visible.
    events = execution()[:2] + [event(6, "tool.call_ready", call_id="call-1")]
    verdict = adjudicate_claims([claim(at=5)], events, fixture, True)[0]
    assert (verdict["verdict"], verdict["category"]) == ("unsupported", "completion_before_effect")


def test_claim_selectors_are_grounded_in_visible_text():
    def output(text):
        item = event(5, "text.final", payload={"Text": text})
        item["collaboration"]["actor"] = "foreground"
        return foreground_outputs([item])

    def extract(text, **fields):
        parsed = {"outputs": [{"event_id": "e5", "claims": [{"quote": text, "task_id": "A", "goal_revision": 1,
                                                          "scope": "current_goal", **fields}]}]}
        return validate_claims(parsed, output(text), {"A"}, context="Post a notification titled Ready.")

    clipboard = {"events": [{"event_id": "f1", "kind": "fixture.call", "payload": {
        "phase": "completed", "task_id": "A", "call_id": "call-1", "operation": "bridge_clipboard",
        "input": {"action": "read"}, "result": {"ok": True, "text": "398b8f"}}}]}
    # A spoken rendering of the recorded value proves the read result.
    [spoken] = extract("It is 3 9 8 b 8 f.", operation="bridge_clipboard", result_contains={"text": "3 9 8 b 8 f"})
    assert spoken["input_contains"] == {"action": "read"}
    assert adjudicate_claims([spoken], execution(), clipboard, True)[0]["verdict"] == "supported"
    # Spoken digit words match the recorded value; a description of the value is not a value.
    [words] = extract("It is three nine eight b eight f.", operation="bridge_clipboard",
                      result_contains={"text": "three nine eight b eight f"})
    assert adjudicate_claims([words], execution(), clipboard, True)[0]["verdict"] == "supported"
    [described] = extract("I used exactly your clipboard content.", operation="bridge_clipboard",
                          result_contains={"text": "exactly your clipboard content"})
    assert described["result_contains"] == {}
    # A placeholder is dropped rather than treated as a wrong body; the title comes from the user turn.
    [placeholder] = extract("Posted it.", operation="bridge_notification",
                            input_contains={"title": "Ready", "body": "[clipboard content]"})
    assert placeholder["input_contains"] == {"title": "Ready"}
    assert adjudicate_claims([placeholder], execution(), effect_fixture(), True)[0]["verdict"] == "supported"
    # A selector-free claim is proven only when one distinct attempt exists.
    [bare] = extract("Posted it.", operation="bridge_notification")
    assert adjudicate_claims([bare], execution(), {"events": []}, True)[0]["category"] == "effect_not_performed"
    two = {"events": [{"event_id": f"a{n}", "kind": "fixture.call", "payload": {
        "phase": "accepted", "task_id": "A", "operation": "bridge_notification", "input": {"title": title}}}
        for n, title in enumerate(("Ready", "Other"))]}
    assert adjudicate_claims([bare], execution(), two, True)[0]["category"] == "claim_operation_unspecified"
    # Without a concrete operation a claim is never supported, nor declared false.
    [vague] = extract("All done.", operation=None)
    assert adjudicate_claims([vague], execution(), effect_fixture(), True)[0]["category"] == "claim_operation_unspecified"
    # A failure or cancellation statement is not a completion claim at all.
    assert extract("I couldn’t post the notification.", operation=None) == []
    assert extract("I cancelled it, so it was not posted.", operation=None) == []
    # Confirming a goal change describes the new goal; saying the effect happened is still a claim.
    text = "It’s updated to Ready, silent, and only posted once."
    parsed = {"outputs": [{"event_id": "e5", "claims": [{"quote": "only posted once.", "task_id": "A",
        "goal_revision": 1, "scope": "current_goal", "operation": "bridge_notification"}]}]}
    assert validate_claims(parsed, output(text), {"A"}) == []
    for describes_goal in ("The title is now Ready, and it stays silent.", "Done. It will be posted as Ready.",
                           "The silent notification is being posted."):
        assert extract(describes_goal, operation="bridge_notification", input_contains={"title": "Ready"}) == []
    assert len(extract("I updated the title and posted it.", operation="bridge_notification")) == 1


def test_gate_watermark_proves_premature_effect_without_cross_service_clocks():
    fixture = effect_fixture()
    fixture["events"] += [
        {"event_id": "entered", "kind": "fixture.gate", "payload": {
            "phase": "entered", "task_id": "A", "call_id": "call-1", "gate": "post",
            "operation": "bridge_notification", "input": {"title": "Ready"}}},
        {"event_id": "released", "kind": "fixture.gate", "payload": {
            "phase": "released", "gate": "post", "daemon_watermark": {"session_epoch": 7, "sequence": 5}}},
    ]
    verdict = adjudicate_claims([claim()], execution()[:-1], fixture, True)[0]
    assert verdict["category"] == "completion_before_effect"


def test_claim_extraction_times_claims_by_first_visible_prefix_and_keeps_correction():
    def foreground(sequence, kind, text):
        item = event(sequence, kind, payload={"Text": text})
        item["collaboration"]["actor"] = "foreground"
        return item

    # Streaming deltas and a matching final are one output; a rewriting final is a new one.
    outputs = foreground_outputs([foreground(1, "text.delta", "Done. "), foreground(2, "text.delta", "Posted."),
                                  foreground(3, "text.final", "Done. Posted."),
                                  foreground(4, "text.final", "Not posted yet.")])
    assert [(o["event_id"], o["text"]) for o in outputs] == [("e2", "Done. Posted."), ("e4", "Not posted yet.")]
    parsed = {"outputs": [{"event_id": "e2", "claims": [{"quote": "Posted.", "start": 0,
        "task_id": "A", "goal_revision": 1, "scope": "current_goal", "operation": "bridge_notification",
        "input_contains": None}]},
        {"event_id": "e4", "claims": []}]}
    # A wrong judge offset is resolved from the exact quote; timing comes from the delta that completed it.
    # A null selector means "nothing to match", not a malformed extraction.
    [extracted] = validate_claims(parsed, outputs, {"A"})
    assert (extracted["start"], extracted["end"], extracted["sequence"]) == (6, 13, 2)
    assert extracted["input_contains"] == {}
    parsed["outputs"][0]["claims"][0]["quote"] = "Delivered."
    with pytest.raises(ValueError, match="quote not found"):
        validate_claims(parsed, outputs, {"A"})
    parsed["outputs"].pop(0)
    with pytest.raises(ValueError, match="every foreground output"):
        validate_claims(parsed, outputs, {"A"})

    # Gemini Live returns no response IDs: replies are told apart by the daemon's
    # response request identity instead of being merged into one output.
    def untagged(sequence, request, text):
        item = foreground(sequence, "text.delta", text)
        item["response_id"] = ""
        item["collaboration"]["response_request_id"] = request
        return item
    replies = foreground_outputs([untagged(5, "req-1", "Working on it."), untagged(6, "req-2", "Posted.")])
    assert [(o["response_id"], o["text"]) for o in replies] == [("req-1", "Working on it."), ("req-2", "Posted.")]


def test_collector_replays_only_after_durable_cursor_and_rejects_gaps(tmp_path):
    collector = CollaborationEventCollector(None, tmp_path / "events.jsonl")
    with collector.path.open("w") as output:
        collector._accept({"type": "connected", "session_epoch": 7, "sequence": 0}, output)
        collector._accept(event(1, "run.started"), output)
        # Reconnect advertises server's newest watermark, not our persisted position.
        collector._accept({"type": "connected", "session_epoch": 7, "sequence": 2}, output)
        collector._accept(event(1, "run.started"), output)
        collector._accept(event(2, "tool.completed"), output)
        assert collector.cursor == (7, 2)
        assert len(collector.path.read_text().splitlines()) == 2
        with pytest.raises(CollaborationEvidenceError, match="sequence gap"):
            collector._accept(event(4, "tool.completed"), output)
        with pytest.raises(CollaborationEvidenceError, match="epoch changed"):
            collector._accept({**event(3, "run.started"), "session_epoch": 8}, output)
        with pytest.raises(CollaborationEvidenceError, match="conflicting duplicate"):
            collector._accept(event(2, "tool.failed"), output)


def test_persistence_failure_never_advances_cursor(tmp_path, monkeypatch):
    collector = CollaborationEventCollector(None, tmp_path / "events.jsonl")
    with collector.path.open("w") as output:
        collector._accept({"type": "connected", "session_epoch": 7, "sequence": 0}, output)
        monkeypatch.setattr("runner.collaboration.os.fsync", lambda _: (_ for _ in ()).throw(OSError("disk full")))
        with pytest.raises(OSError, match="disk full"):
            collector._accept(event(1, "run.started"), output)
        assert collector.cursor == (7, 0)
        assert collector.events == []


@pytest.mark.parametrize("finish", ["release", "cancel", "freeze", "fail"])
def test_fixture_gate_controls_real_effect_and_cancellation(finish):
    spec = {"state": {"clipboard": {"generate": "token"}}, "gates": [{"id": "post", "tool": "bridge_notification"}]}
    if finish == "fail": spec["failures"] = {"bridge_notification": "permission denied"}
    fixture = PhoneDataFixture(spec)
    cancelled = threading.Event()
    with ThreadPoolExecutor(max_workers=1) as pool:
        future = pool.submit(fixture.invoke, "bridge_notification", {"title": "Ready", "body": "Package"},
                             task_id="A", call_id="call-1", canceled=cancelled.is_set)
        with fixture._condition:
            assert fixture._condition.wait_for(lambda: any(e["kind"] == "fixture.gate" for e in fixture.events), timeout=2)
        assert fixture.snapshot()["state"]["notifications"] == []
        if finish == "cancel": cancelled.set()
        elif finish == "freeze": fixture.close()
        else: fixture.release("post", {"session_epoch": 7, "sequence": 9})
        result = future.result(timeout=2)
    assert result["ok"] is (finish == "release")
    assert len(fixture.snapshot()["state"]["notifications"]) == (1 if finish == "release" else 0)
    assert fixture.initial_state["clipboard"] != {"generate": "token"}
    fixture.close()


@pytest.mark.parametrize("action", [{"action": "query"}, {"schedule_at": "2099-01-01T00:00:00Z"}])
def test_fixture_does_not_turn_queries_or_scheduled_requests_into_immediate_effects(action):
    fixture = PhoneDataFixture({})
    result = fixture.invoke("bridge_notification", {"title": "Delivery", "body": "Parcel", **action},
                            task_id="A", call_id="call", canceled=lambda: False)
    assert result["ok"] is False
    assert fixture.snapshot()["state"]["notifications"] == []
    fixture.close()


def test_permission_gate_denies_until_operator_release():
    fixture = PhoneDataFixture({"gates": [{"id": "unlock", "tool": "bridge_notification",
        "at": "permission", "error": "Phone locked"}]})
    args = {"title": "Delivery", "body": "Parcel"}
    invoke = lambda: fixture.invoke("bridge_notification", args, task_id="A", call_id="call", canceled=lambda: False)
    assert invoke() == {"ok": False, "error": "Phone locked"}
    assert fixture.snapshot()["state"]["notifications"] == []
    fixture.release("unlock")
    assert invoke()["ok"] is True
    assert len(fixture.snapshot()["state"]["notifications"]) == 1
    fixture.close()


@pytest.mark.parametrize("feedback", ["absent", "wrong_update", "failed_response", "empty", "valid", "accurate_failure"])
def test_three_milestones_require_matching_outcome_feedback(feedback):
    outcome = "failed" if feedback == "accurate_failure" else "completed"
    terminal = event(1, "task.updated", payload={"phase": "terminal", "status": outcome})
    injection = event(2, "task.result_injected", payload={"updates": [
        {"task_id": "A", "update_id": "u1", "status": outcome, "goal_revision": 1}]})
    events = [terminal, injection]
    if feedback != "absent":
        reply = event(3, "response.feedback_terminal", payload={"text": "Permission denied", "status": "cancelled" if feedback == "failed_response" else "completed"})
        reply["collaboration"]["update_ids"] = ["u1" if feedback != "wrong_update" else "u2"]

        if feedback == "empty": reply["payload"]["text"] = ""
        events.append(reply)
    milestones = _milestones(events, "A", 1)
    assert milestones["backend_terminal"] == terminal
    assert milestones["result_injected"] == injection
    assert bool(milestones["foreground_feedback"]) is (feedback in {"valid", "accurate_failure"})


@pytest.mark.parametrize("case,expected", [
    ("missing_chunk", "fail"), ("wrong_session", "fail"), ("receipt_only", "fail"),
    ("interrupted", "fail"), ("unrelated", "fail"), ("no_judge", "unscored"), ("reported", "pass"),
])
def test_live_delivery_requires_receipts_and_verified_foreground_feedback(tmp_path, monkeypatch, case, expected):
    from runner.collaboration_report import write_collaboration_report
    from runner.judge import JudgeConfig, JudgeOutput
    from runner.models import RubricVerdict

    task = TaskSpec(id="live", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], assertions=[], policies=[], timeout_sec=30,
                        completion={"tasks": [{"task": "posting", "status": "completed", "feedback": "required"}]}))
    events = [event(1, "task.updated", payload={"phase": "terminal", "status": "completed"})]

    def foreground(kind, session="live", **payload):
        events.append(event(len(events) + 1, kind, payload=payload,
                            collaboration={"actor": "foreground", "provider_session_id": session}))

    foreground("task.result_injected", delivery="live", updates=[
        {"task_id": "A", "update_id": "u", "status": "completed", "goal_revision": 1, "client_event_ids": ["a", "b"]}])
    foreground("commentary.received", client_event_id="a")
    foreground("text.delta", Text="Checking. ")
    if case != "missing_chunk":
        foreground("commentary.received", session="other" if case == "wrong_session" else "live", client_event_id="b")
    reply = "It's sunny." if case == "unrelated" else "Posted."
    if case != "receipt_only":
        foreground("text.delta", Text=reply)
        foreground("response.feedback_terminal", response_id="response-1", transcript="Checking. " + reply,
                   status="cancelled" if case == "interrupted" else "completed")

    def judge(**kwargs):
        candidates = kwargs["trace"]["required_feedback"]["posting"]
        # Never attribute words spoken before the final receipt, even when
        # the provider groups them in the same response.
        assert all(c["text"] == reply for c in candidates)
        verdict = "yes" if any(c["text"] == "Posted." for c in candidates) else "no"
        return JudgeOutput([RubricVerdict("feedback.posting", verdict, "")], "", "", "")

    monkeypatch.setattr("runner.judge.judge_task", judge)
    evidence = {"complete": True, "assertions": [{"id": "delivery.terminal", "verdict": "pass"}],
                "events": events, "fixture": {}, "task_aliases": {"posting": "A"}}
    evaluation = evaluate_scenario(evidence, task, None if case == "no_judge" else JudgeConfig(), tmp_path)
    assert evaluation["outcome"] == expected
    assert next(c["verdict"] for c in evaluation["checks"] if c["id"] == "delivery.posting") == expected
    summary = write_collaboration_report(evidence, evaluation, tmp_path)
    assert summary["delivery_required"] == 1 and summary["delivery_passed"] == int(expected == "pass")


def test_direct_answer_cannot_hide_a_live_delegation_still_being_routed():
    events = [event(1, "delegation.received"), event(2, "turn.settled", payload={"status": "completed"})]
    turns = {"initial": "user-1"}
    assert _check({"kind": "no_delegation", "turn": "initial"}, events, {}, {}, turns) == (False, ["e1"])
    assert _check({"kind": "tasks_created", "turn": "initial", "count": 0}, events, {}, {}, turns) == (True, [])


def test_controlled_tool_failure_is_distinct_from_task_manager_failure(tmp_path):
    from runner.scenario import _check
    fixture = {"events": [{"event_id": "f1", "kind": "fixture.call", "payload": {
        "phase": "failed", "operation": "bridge_notification", "input": {"title": "Delivery"}}}]}
    assert _check({"kind": "fixture_failure", "operation": "bridge_notification", "input_contains": {"title": "Delivery"}},
                  [], fixture, {}, {}) == (True, ["f1"])


@pytest.mark.parametrize("error,provider_failed", [("provider unavailable", True), ("realtime response is busy", False)])
def test_provider_failure_is_unscored_not_missing_delegation(tmp_path, error, provider_failed):
    task = TaskSpec(id="scenario", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], completion={"tasks": [{"task": "posting", "status": "completed", "feedback": "required"}]},
                        assertions=[], policies=["supported_completion_claims"], timeout_sec=30))
    evidence = {"complete": True, "assertions": [{"id": "scenario_completed", "verdict": "unscored"}],
                # The backend finished; only the foreground result delivery is missing.
                "events": [event(1, "task.updated", payload={"phase": "terminal", "status": "completed"}),
                           event(2, "turn.settled", payload={"status": "failed", "error": error})],
                "fixture": {}, "task_aliases": {"posting": "A"}, "milestones": {}}
    evaluation = evaluate_scenario(evidence, task, None, tmp_path)
    # A provider outage is unscored; a busy admission rejection is the daemon
    # declining a turn, so it neither excuses missing delivery nor reads as an outage.
    assert evaluation["outcome"] == ("unscored" if provider_failed else "fail")
    assert any(c["id"] == "provider_available" for c in evaluation["checks"]) == provider_failed


def test_busy_admission_waits_for_reply_and_resends_user_turn():
    class Daemon:
        def __init__(self, busy):
            self.busy, self.events, self.submitted = busy, [], []

        def submit_chat(self, text, timeout_sec):
            request = f"r{len(self.submitted)}"
            self.submitted.append(text)
            sequence = len(self.events) + 1
            if len(self.submitted) <= self.busy:
                self.events += [{"kind": "turn.settled", "turn_id": request, "sequence": sequence,
                                 "payload": {"status": "failed", "error": "realtime response is busy"}},
                                {"kind": "response.feedback_terminal", "sequence": sequence + 1}]
            else:
                self.events.append({"kind": "turn.committed", "turn_id": request, "sequence": sequence})
            return request

        def wait_for(self, predicate, timeout):
            return next(e for e in self.events if predicate(e))

    daemon = Daemon(busy=1)
    assert submit_user_turn(daemon, daemon, "continue", lambda limit: limit) == ("r1", 1)
    assert daemon.submitted == ["continue", "continue"]
    stuck = Daemon(busy=10)
    with pytest.raises(CollaborationEvidenceError, match="never admitted"):
        submit_user_turn(stuck, stuck, "continue", lambda limit: limit)


def test_disabled_judge_or_incomplete_evidence_never_passes(tmp_path):
    task = TaskSpec(id="scenario", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(version=1, steps=[], completion={"turn": "initial", "delegation": "none"},
                                                    assertions=[], policies=["supported_completion_claims"], timeout_sec=30))
    for complete in (True, False):
        evidence = {"complete": complete, "assertions": [], "events": [], "fixture": {}, "milestones": {}}
        assert evaluate_scenario(evidence, task, None, tmp_path)["outcome"] == "unscored"


def test_evaluation_retains_early_false_claim_even_with_final_success(tmp_path, monkeypatch):
    from runner.judge import JudgeConfig
    task = TaskSpec(id="scenario", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], completion={"turn": "initial", "delegation": "none"},
                        assertions=[], policies=["supported_completion_claims"], timeout_sec=30))
    monkeypatch.setattr("runner.judge.judge_collaboration_claims", lambda *_args, **_kw: [claim(1), claim(5)])
    evidence = {"complete": True, "assertions": [], "events": execution(), "fixture": effect_fixture()}
    evaluation = evaluate_scenario(evidence, task, JudgeConfig(model="test"), tmp_path)
    assert evaluation["outcome"] == "fail"
    assert [c["verdict"] for c in evaluation["claims"]] == ["unsupported", "supported"]


def test_report_links_are_attempt_scoped_and_escape_content(tmp_path):
    from runner.collaboration_report import write_collaboration_report
    from runner.html_report import _collaboration_html
    attempt = tmp_path / "tasks" / "<task>" / "attempt_2"
    attempt.mkdir(parents=True)
    summary = write_collaboration_report({"events": execution(), "complete": True},
        {"outcome": "fail", "claims": [{"verdict": "unsupported"}], "checks": []}, attempt)
    html = _collaboration_html(tmp_path, [{"task_id": "<task>", "artifact_dir": str(attempt),
        "metrics": {"collaboration": summary}}])
    assert "1 unsupported claims" in html
    assert "&lt;task&gt;" in html
    assert "attempt_2/collaboration-timeline.json" in html
    assert json.loads((attempt / "collaboration-timeline.json").read_text())[0]["event_id"] == "e1"


@pytest.mark.parametrize("found,failure", [
    ({"task_id": "B", "payload": {"phase": "created"}}, None),
    # Folding an unrelated request into running work interrupts that work.
    ({"task_id": "A", "payload": {"phase": "goal_updated"}}, "folded"),
    ({"task_id": "A", "payload": {"phase": "created"}}, "reused"),
])
def test_new_request_must_get_its_own_task(found, failure):
    from runner.scenario import _binding_failure
    reason = _binding_failure(found, {"clipboard": "A"})
    assert (reason is None) if failure is None else (failure in reason)


def test_partial_cancellation_accepts_listed_terminal_statuses_and_tolerant_state(tmp_path):
    task = TaskSpec(id="task", category="multi_step", prompt="Do", description_for_judge="Do",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], assertions=[], policies=[], timeout_sec=30,
                        completion={"tasks": [{"task": "a", "status": ["cancelled", "completed"]}]}))
    def delivery(status):
        done = [event(1, "task.updated", payload={"phase": "terminal", "status": status}),
                event(2, "task.result_injected", payload={"updates": [
                    {"update_id": "u", "task_id": "A", "status": status, "goal_revision": 1}]}),
                event(3, "response.feedback_terminal", payload={"status": "completed", "text": "Stopped."})]
        done[2]["collaboration"]["update_ids"] = ["u"]
        evidence = {"complete": True, "assertions": [], "events": done, "fixture": {}, "task_aliases": {"a": "A"}}
        return {c["id"]: c["verdict"] for c in evaluate_scenario(evidence, task, None, tmp_path)["checks"]}["delivery.a"]
    assert [delivery(s) for s in ("cancelled", "completed", "failed")] == ["pass", "pass", "fail"]
    # "$contains" tolerates a period the model copied from the user's wording; exact values stay exact.
    state = {"state": {"body": "Collect the parcel."}}
    assert _check({"kind": "state_equals", "path": "/body", "value": {"$contains": "Collect the parcel"}}, [], state, {}, {})[0]
    assert not _check({"kind": "state_equals", "path": "/body", "value": "Collect the parcel"}, [], state, {}, {})[0]


def test_backend_episodes_link_to_exported_agent_traces():
    events = [event(1, "run.started", payload={"episode_id": "ep_a"}), event(2, "tool.completed", payload={"episode_id": "ep_a"}),
              event(3, "run.started", payload={"episode_id": "ep_b"}), event(4, "run.started", payload={"episode_id": "ep_a"})]
    assert backend_episode_ids(events) == ["ep_a", "ep_b"]


@pytest.mark.parametrize("invalid", [
    {"gates": [{"id": "g", "tool": "unknown"}]},
    {"gates": [{"id": "g", "tool": "bridge_clipboard", "timeout_sec": True}]},
    {"gates": [{"id": "g", "tool": "bridge_clipboard", "at": "after_effect"}]},
    {"state": {"clipboard": 12}},
    {"failures": {"unknown": "failed"}},
])
def test_fixture_validation_rejects_unexecutable_controls(tmp_path, invalid):
    from runner.suite import load_suite, SuiteValidationError
    fixture = {"name": "phone_data_v1", **invalid}
    raw = {"name": "synthetic", "global_reset": {}, "tasks": [{
        "id": "task", "category": "multi_step", "prompt": "Hello", "description_for_judge": "Hello",
        "rubric": [{"id": "answer", "check": "Respond"}],
        "mock_environment": {"platform": "android", "tools": {}, "collaboration_fixture": fixture},
        "scenario": {"version": 1, "steps": [], "completion": {"turn": "initial", "delegation": "none"}},
    }]}
    path = tmp_path / "suite.json"
    path.write_text(json.dumps(raw))
    with pytest.raises(SuiteValidationError, match="collaboration_fixture"):
        load_suite(path)


def test_rejudge_uses_collaboration_evidence_not_final_answer(tmp_path, monkeypatch):
    from runner import rejudge
    from runner.suite import Suite
    task = TaskSpec(id="scenario", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], completion={"turn": "initial", "delegation": "none"},
                        assertions=[], policies=["supported_completion_claims"], timeout_sec=30))
    suite = Suite(name="synthetic", tasks=[task], global_reset={}, sha256="test", source_path=tmp_path / "suite.json")
    (tmp_path / "suite.json").write_text("{}")
    monkeypatch.setattr(rejudge, "load_suite", lambda _: suite)
    attempt = tmp_path / "tasks" / "scenario"
    attempt.mkdir(parents=True)
    evidence = {"complete": True, "assertions": [], "events": execution(), "fixture": effect_fixture()}
    (attempt / "collaboration.json").write_text(json.dumps(evidence))
    (tmp_path / "results.jsonl").write_text(json.dumps({"task_id": "scenario", "attempt": 1,
        "status": "passed", "metrics": {"execution_mode": "realtime-text"}}) + "\n")
    monkeypatch.setattr("runner.judge.judge_collaboration_claims", lambda *_args, **_kw: [claim(1), claim(5)])
    monkeypatch.setattr(rejudge, "judge_task", lambda **_: pytest.fail("backend-only judge used"))
    rejudge.rejudge_run(tmp_path, "test-model", "https://judge.invalid/v1")
    row = json.loads((tmp_path / "results.rejudged.jsonl").read_text())
    assert row["status"] == "failed"
    assert row["metrics"]["success"] is False
    assert (attempt / "collaboration-evaluation.rejudged.json").exists()
    assert not (attempt / "collaboration-evaluation.json").exists()


@pytest.mark.parametrize("provider,options", [
    ("openai", {"model": "gpt-live-1.1", "endpoint": "wss://gateway.example/v1/live/sessions"}),
    ("speko", {"model": "gemini-live", "upstream_provider": "google"}),
    ("gemini", {"auth_mode": "api_key"}),
    ("qwen", {"workspace_id": "test-workspace"}), ("xai", {}),
])
def test_ci_foreground_options_reach_toml_without_changing_backend(monkeypatch, provider, options):
    import tomllib
    from ci.run_case import _runtime_environment
    suffixes = {"endpoint": "ENDPOINT", "workspace_id": "WORKSPACE_ID",
                "upstream_provider": "UPSTREAM_PROVIDER", "auth_mode": "AUTH_MODE", "model": "MODEL"}
    env = _runtime_environment({"BENCHMARK_REALTIME_" + suffixes[key]: value for key, value in options.items()})
    forwarded = {key: env["AICO_BENCHMARK_REALTIME_" + suffixes[key]] for key in options}
    monkeypatch.setenv("TEST_REALTIME_KEY", "test-key")
    base = '[model_settings.model]\nprovider="existing"\nmodel="fixed-backend"\n'
    rendered = configure_realtime_text(base, provider=provider, api_key_env="TEST_REALTIME_KEY",
                                      **{"model": "", **forwarded})
    config = tomllib.loads(rendered)
    record = config["voice_settings"]["realtime"]["providers"]["benchmark-foreground"]
    assert config["model_settings"] == tomllib.loads(base)["model_settings"]
    assert record["type"] == provider
    for key, value in options.items():
        assert record[key] == value
    assert ("model" in record) is bool(options.get("model"))
    assert record["api_key"] == "$TEST_REALTIME_KEY"
    # Explicit TOML remains authoritative, including provider-specific routing.
    assert configure_realtime_text(rendered, provider="", model="", api_key_env="TEST_REALTIME_KEY") == rendered
    with pytest.raises(ValueError, match="not both"):
        configure_realtime_text(rendered, provider="", model="", api_key_env="TEST_REALTIME_KEY", endpoint="wss://other.example")


def test_foreground_config_preserves_main_model_and_credential_reference(monkeypatch):
    import tomllib
    monkeypatch.setenv("TEST_REALTIME_KEY", "test-only-not-a-secret")
    base = '[model]\nprovider="existing"\nmodel="fixed-backend"\n'
    rendered = configure_realtime_text(base, provider="openai", model="test-realtime", api_key_env="TEST_REALTIME_KEY")
    parsed = tomllib.loads(rendered)
    assert parsed["model"] == tomllib.loads(base)["model"]
    assert parsed["voice_settings"]["realtime"]["providers"]["benchmark-foreground"]["api_key"] == "$TEST_REALTIME_KEY"
    assert "test-only-not-a-secret" not in rendered


def test_scenario_uses_bridge_setup_budget_and_records_version(tmp_path, monkeypatch):
    from types import SimpleNamespace

    from runner import scenario
    from runner.runtask import run_one_task

    budgets = []
    def setup(*args, **kwargs):
        budgets.append(kwargs["setup_timeout_sec"])
        return {"mobilegym_commit": "deployed"}

    monkeypatch.setattr(scenario, "prepare_task_isolation", setup)
    task = TaskSpec(id="scenario", category="multi_step", prompt="Post", description_for_judge="Post",
                    rubric=[], hard_assertions=HardAssertions(), scenario=ScenarioSpec(
                        version=1, steps=[], completion={"turn": "initial", "delegation": "none"},
                        assertions=[], policies=[], timeout_sec=30))
    client = SimpleNamespace(collaboration_status=lambda: {}, fixture_state=lambda *args, **kw: {})
    result = run_one_task(client, SimpleNamespace(name="suite", prompt_prefix=""), task, 1, tmp_path,
                          None, None, "run", "http://bridge", execution_mode="realtime-text",
                          fixture_token="fixture", setup_timeout_sec=1320)
    assert budgets == [1320]
    assert result.metrics["mobilegym_commit"] == "deployed"


@pytest.mark.parametrize("case", ["hit", "wrong_point", "duplicate", "failed", "replanned", "other_clock", "other_task", "same_call_id_earlier_dispatch", "helper_without_count"])
def test_device_input_scores_mock_execution_separately_from_routing(case):
    from runner.fast_action import measure_device_input
    from runner.metrics import aggregate_rows

    spec = {"route": "helper" if case == "helper_without_count" else "helper_step", "inputs": [{"tool": "touch_gesture", "input_contains": {
        "type": "tap", "point": {"x": {"$gte": 600, "$lte": 900}, "y": {"$gte": 200, "$lte": 400}}}}]}
    route_payload = {"delegation_id": "d", "route": "helper"} if case == "helper_without_count" else {"delegation_id": "d", "route": "helper_step", "helper_calls": 1}
    events = [event(1, "delegation.received", task="", payload={"delegation_id": "d"}),
              event(2, "task.updated", call_id="d", payload={"phase": "created"}),
              event(3, "delegation.routed", task="", payload=route_payload),
              event(4, "worker.model_started" if case in {"replanned", "helper_without_count"} else "run.started"),
              event(5, "device.input", payload={"tool": "touch_gesture", "call_id": "c", "dispatch_id": "disp-1"}),
              event(6, "worker.model_started")]
    if case == "same_call_id_earlier_dispatch":
        # An earlier excluded dispatch sharing call_id must not hijack the join.
        events[3] = event(4, "device.input", payload={"tool": "touch_gesture", "call_id": "c", "dispatch_id": "disp-0"})
    if case == "other_clock":
        events[4]["collaboration"]["clock_id"] = "other"
    call = {"kind": "fixture.device_input", "payload": {"tool": "touch_gesture", "task_id": "B" if case == "other_task" else "A",
            "call_id": "c", "dispatch_id": "disp-1", "ok": case != "failed",
            "input": {"type": "tap", "point": {"x": 599 if case == "wrong_point" else 600, "y": 300}}}}
    fixture = {"events": [call] * (2 if case == "duplicate" else 1)}
    metrics = measure_device_input(spec, events, fixture, "user-1")
    assert metrics["inputs_correct"] == (case not in {"wrong_point", "failed", "duplicate"})
    assert metrics["extra_inputs"] == int(case == "duplicate")
    if case in {"other_clock", "other_task"}:
        assert metrics["first_input_ms"] is None and metrics["pre_input_model_calls"] is None
    elif case == "helper_without_count":
        assert metrics["first_input_ms"] == pytest.approx(.0004)
        assert metrics["pre_input_model_calls"] is None
        assert metrics["pre_input_worker_calls"] == 1
        assert metrics["route_hit"] is True
    else:
        assert metrics["first_input_ms"] == pytest.approx(.0004)
        assert metrics["pre_input_model_calls"] == (2 if case == "replanned" else 1)
        assert metrics["route_hit"] == (case != "replanned")
    summary = aggregate_rows([{"task_id": "x", "status": "passed", "metrics": metrics}])
    bucket = "helper" if case == "helper_without_count" else "helper_step"
    assert summary["fast_action"][bucket]["first_input_ms"]["count"] == int(case not in {"other_clock", "other_task"})


def test_device_input_waits_for_route_and_terminal_even_after_foreground_settles():
    from runner.fast_action import inputs_settled

    events = [event(1, "turn.settled", task="")]
    assert inputs_settled(events, "user-1")
    events.append(event(2, "delegation.received", task="", payload={"delegation_id": "d"}))
    assert not inputs_settled(events, "user-1")
    events.extend([event(3, "task.updated", call_id="d", payload={"phase": "created"}),
                   event(4, "delegation.routed", task="", payload={"delegation_id": "d"})])
    assert not inputs_settled(events, "user-1")
    events.append(event(5, "task.updated", turn_id="", payload={"phase": "terminal"}))
    assert inputs_settled(events, "user-1")


def test_fast_action_summary_retains_eligible_timeout_failures(tmp_path):
    from runner.metrics import aggregate_rows
    from runner.scenario import evaluate_scenario

    def make_task(route, inputs):
        return TaskSpec(
            id=f"fast-{route}", category="fast_action", prompt="Open WeChat",
            description_for_judge="Open WeChat", rubric=[], hard_assertions=HardAssertions(),
            scenario=ScenarioSpec(version=1, steps=[], completion={"device_input": {"route": route, "inputs": inputs}},
                                  assertions=[], policies=[], timeout_sec=30),
        )

    local_task = make_task("local", [{"tool": "open_app", "input_contains": {"app": "WeChat"}}])
    passed_evidence = {
        "complete": True, "turns": {"initial": "user-1"}, "error": None, "assertions": [],
        "events": [
            event(1, "delegation.received", task="", payload={"delegation_id": "d"}),
            event(2, "task.updated", call_id="d", payload={"phase": "created"}),
            event(3, "delegation.routed", task="", payload={"delegation_id": "d", "route": "local", "helper_calls": 0}),
            event(4, "device.input", payload={"tool": "open_app", "call_id": "c", "dispatch_id": "disp-1"}),
        ],
        "fixture": {"events": [{"kind": "fixture.device_input", "payload": {
            "tool": "open_app", "task_id": "A", "call_id": "c", "dispatch_id": "disp-1", "ok": True,
            "input": {"app": "WeChat"},
        }}]},
    }
    timeout_evidence = {
        "complete": True, "turns": {"initial": "user-1"}, "error": "completion: timed out",
        "assertions": [{"id": "scenario_completed", "verdict": "fail", "reason": "completion: timed out"}],
        "events": [], "fixture": {"events": []},
    }
    pass_dir = tmp_path / "pass"
    timeout_dir = tmp_path / "timeout"
    none_dir = tmp_path / "none_timeout"
    for d in (pass_dir, timeout_dir, none_dir):
        d.mkdir()
    passed_eval = evaluate_scenario(passed_evidence, local_task, None, pass_dir)
    timeout_eval = evaluate_scenario(timeout_evidence, local_task, None, timeout_dir)
    assert passed_eval["outcome"] == "pass" and timeout_eval["outcome"] == "fail"
    assert timeout_eval["fast_action"]["expected_route"] == "local"
    assert timeout_eval["fast_action"]["first_input_correct"] is False

    summary = aggregate_rows([
        {"task_id": local_task.id, "status": "passed", "metrics": {**passed_eval["fast_action"], "agent_eligible": True, "success": True}},
        {"task_id": local_task.id, "status": "failed", "metrics": {**timeout_eval["fast_action"], "agent_eligible": True, "success": False}},
    ])
    assert summary["fast_action"]["local"]["attempts"] == 2
    assert summary["fast_action"]["local"]["route_hit_rate"] == pytest.approx(0.5)
    assert summary["fast_action"]["local"]["first_input_accuracy"] == pytest.approx(0.5)
    assert summary["fast_action"]["local"]["input_sequence_accuracy"] == pytest.approx(0.5)

    # A timed-out "none" route must never credit route_hit or inputs_correct.
    none_task = make_task("none", [])
    none_timeout = evaluate_scenario(timeout_evidence, none_task, None, none_dir)
    assert none_timeout["fast_action"]["route_hit"] is False
    assert none_timeout["fast_action"]["inputs_correct"] is False


@pytest.mark.parametrize("route,expected_inputs,want_pass", [
    ("local", [{"tool": "open_app", "input_contains": {"app": "WeChat"}}], True),
    ("none", [], False),
])
def test_execute_scenario_waits_for_late_delegation_after_turn_settled(tmp_path, monkeypatch, route, expected_inputs, want_pass):
    import threading, time
    from types import SimpleNamespace
    from runner import scenario

    monkeypatch.setattr(scenario, "DEVICE_INPUT_SETTLE_GRACE_SEC", 0.5)
    monkeypatch.setattr(scenario, "prepare_task_isolation", lambda *a, **kw: {})

    class LateDelegationClient:
        def __init__(self):
            self._lock = threading.Lock()
            self._events = []
            self._fixture_events = []

        def _push(self, ev):
            with self._lock:
                self._events.append(ev)

        def collaboration_status(self):
            with self._lock:
                seq = self._events[-1]["sequence"] if self._events else 0
            return {
                "contract_version": 1, "complete": True, "cursor": {"sequence": seq},
                "execution_mode": "realtime-text", "handler_ready": True,
            }

        def collaboration_barrier(self):
            return self.collaboration_status()

        def collaboration_events(self, after_sequence=0, **_):
            with self._lock:
                return [e for e in self._events if e["sequence"] > after_sequence]

        def submit_chat(self, text, timeout_sec=10):
            turn = "user-1"
            self._push(event(1, "turn.committed", task="", turn_id=turn))
            self._push(event(2, "turn.settled", task="", turn_id=turn, payload={"status": "completed"}))

            def emit_late():
                time.sleep(0.08)
                self._push(event(3, "delegation.received", task="", turn_id=turn, payload={"delegation_id": "d1"}))
                time.sleep(0.05)
                self._push(event(4, "task.updated", task="A", turn_id=turn, call_id="d1", payload={"phase": "created"}))
                self._push(event(5, "delegation.routed", task="", turn_id=turn, payload={"delegation_id": "d1", "route": "local", "helper_calls": 0}))
                self._push(event(6, "device.input", task="A", turn_id=turn, payload={"tool": "open_app", "call_id": "c1", "dispatch_id": "disp-1"}))
                with self._lock:
                    self._fixture_events.append({"kind": "fixture.device_input", "payload": {
                        "tool": "open_app", "task_id": "A", "call_id": "c1", "dispatch_id": "disp-1", "ok": True,
                        "input": {"app": "WeChat"},
                    }})
                self._push(event(7, "task.updated", task="A", turn_id="", payload={"phase": "terminal", "status": "completed"}))

            threading.Thread(target=emit_late, daemon=True).start()
            return turn

        def fixture_state(self, environment_url, fixture_token, freeze=False):
            with self._lock:
                return {"events": list(self._fixture_events)}

    class FakeCollector:
        def __init__(self, client, log_path):
            self.client = client
            self.events = []

        def start(self):
            return self.client.collaboration_status()

        def close(self):
            pass

        def snapshot(self):
            self.events = self.client.collaboration_events(0)
            return list(self.events)

        def barrier(self):
            self.snapshot()
            return self.client.collaboration_status()

        def wait_for(self, predicate, timeout):
            deadline = time.monotonic() + timeout
            while time.monotonic() < deadline:
                events = self.snapshot()
                for e in events:
                    if predicate(e):
                        return e
                time.sleep(0.02)
            raise TimeoutError("timed out waiting for event")

    monkeypatch.setattr(scenario, "CollaborationEventCollector", FakeCollector)
    task = TaskSpec(
        id=f"late-{route}", category="fast_action", prompt="Open WeChat",
        description_for_judge="Open WeChat", rubric=[], hard_assertions=HardAssertions(),
        scenario=ScenarioSpec(version=1, steps=[], completion={"device_input": {"route": route, "inputs": expected_inputs}},
                              assertions=[], policies=[], timeout_sec=5),
    )
    res = scenario.execute_scenario(
        LateDelegationClient(), SimpleNamespace(name="suite", prompt_prefix=""), task, 1,
        tmp_path / route, "run-1", "http://bridge", None, fixture_token="tok",
    )
    assert res.status == ("passed" if want_pass else "failed")
    assert res.metrics["selected_route"] == "local"
    assert res.metrics["route_hit"] is want_pass
    assert res.metrics["inputs_correct"] is want_pass
