"""Behavioral contracts for unattended improvements, using synthetic evidence only."""
from __future__ import annotations

import asyncio
import base64
from datetime import datetime, timedelta, timezone
import io
import json
from pathlib import Path
import re
import stat
import subprocess
import time
import zipfile

import httpx
import pytest

from ci.auto_improve import control, driver, evidence, execution, github, issues, policy, review


AUDIT_OUTPUT = {"verdict": "confirmed", "targets": ["a:one"], "reason": "Fresh trace shows the same failure",
                "title": "Saves one-off plans",
                "summary": "The agent stores a one-off appointment as long-term memory.",
                "impact": "Memory fills with transient facts.", "reproduction": "Run the task once.",
                "expected": "No memory is saved.", "actual": "A fact memory is saved.",
                "root_cause": "The admission rule accepts dated plans.", "code_locations": ["src/agent/memory.go:12"],
                "evidence": ["attempts/x/tasks/t/trace.json"], "acceptance_criteria": ["The task passes 2/3 attempts"],
                "fix_direction": "", "fix_layer": "go_code", "model_dependent": True}


def row(repeat, success=True, **metrics):
    return {"repeat": repeat, "status": "passed" if success else "failed", "metrics": {
        "agent_eligible": True, "success": success, "tool_calls": 3, "total_tokens": 100, **metrics}}


def test_window_keeps_each_days_outcome_and_exact_task_definition(tmp_path):
    for number, status in ((41, "failed"), (42, "passed")):
        run = tmp_path / f"benchmark/runs/ci-{number}-1-case"
        run.mkdir(parents=True)
        (run / "manifest.json").write_text(json.dumps({"git_sha": str(number)}))
        (run / "suite.json").write_text(json.dumps({"tasks": [{"id": "t", "rubric": [str(number)]}]}))
        (run / "results.jsonl").write_text(json.dumps({"task_id": "t", "status": status}) + "\n")
    failures, warnings = evidence.source_failures_window(tmp_path, [("41", "1"), ("42", "1")], {})
    assert not warnings and len(failures) == 1
    f = failures[0]
    assert (f["failure_count"], f["run_count"]) == (1, 2)
    assert [(o["source"], o["status"], o["task"]["rubric"]) for o in f["observations"]] == [
        ("41-1", "failed", ["41"]), ("42-1", "passed", ["42"])]


def test_exclude_judge_errors_per_attempt_before_loading_evidence(tmp_path):
    for number in (41, 42):
        run = tmp_path / f"benchmark/runs/ci-{number}-1-case"
        run.mkdir(parents=True)
        (run / "manifest.json").write_text("{}")
        rows = [{"task_id": task, "status": "judge_error"} for task in ("only", "mixed", "passed")]
        if number == 42:
            rows.extend([{"task_id": "mixed", "attempt": 2, "status": "failed",
                          "metrics": {"error": "request judge failed"}},
                         {"task_id": "passed", "attempt": 2, "status": "passed"}])
        (run / "results.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows))
        detail = run / "tasks/mixed/attempt_1"
        detail.mkdir(parents=True)
        (detail / "trace.json").write_text("invalid JSON must never be loaded")
    excluded = {}
    failures, warnings = evidence.source_failures_window(
        tmp_path, [("41", "1"), ("42", "1")], {}, excluded_judge_errors=excluded)
    assert not warnings and excluded == {"41-1": 3, "42-1": 3}
    [failure] = failures
    assert (failure["key"], failure["failure_count"], failure["run_count"]) == ("case:mixed", 1, 1)
    [attempt] = failure["observations"]
    assert attempt["repeat"] == 2 and attempt["metrics"]["error"] == "request judge failed"
    assert policy.failing_runs(failures, ["case:mixed"]) == 1


def test_tool_error_symptom_matches_only_failed_tool_results():
    symptom = {"kind": "tool_error", "pattern": "socket"}
    ok = {"content": json.dumps({"ok": True, "text": "socket ready"})}
    failed = {"content": json.dumps({"ok": False, "error": "socket missing"})}
    assert policy.symptom_matches(symptom, {}, [{"tool_results": [ok]}]) == []
    assert policy.symptom_matches(symptom, {}, [{"tool_results": [ok, failed]}]) == [failed["content"]]


def test_source_selection_delays_and_deduplicates():
    now = datetime(2026, 1, 20, tzinfo=timezone.utc)
    def run(number, hours, **extra):
        return {"id": number, "run_attempt": 1, "status": "completed", "event": "schedule", "head_branch": "main",
                "conclusion": "success", "created_at": (now - timedelta(hours=hours + 1)).isoformat(),
                "updated_at": (now - timedelta(hours=hours)).isoformat(), **extra}
    runs = [run(1, 4), run(2, 2), run(3, 6, event="pull_request"), run(4, 6, head_branch="fork"), run(5, 24 * 15), run(6, 5)]
    assert [r["id"] for r in github.choose_window(runs, set(), branch="main", now=now)] == [6, 1]
    assert github.choose_window(runs, {"1-1", "6-1"}, branch="main", now=now) == []
    assert github.choose_window(runs, set(), branch="main", now=now, requested=("4",)) == []
    assert github.choose_window(runs, {"1-1"}, branch="main", now=now, requested=("1",))[0]["id"] == 1
    # Older late-finishing runs must not be lost behind a newer processed run.
    assert github.choose_window(runs, {"1-1"}, branch="main", now=now)[0]["id"] == 6
    with pytest.raises(ValueError, match="budget"):
        github.choose_window(runs, set(), branch="main", now=now, limit=1)


@pytest.mark.parametrize("branch", ["release", "develop", "refs/heads/main", ""])
def test_non_main_discovery_and_publication_are_rejected_before_side_effects(tmp_path, branch):
    now = datetime.now(timezone.utc)
    with pytest.raises(ValueError, match="only supports main"):
        github.choose_window([], set(), branch=branch, now=now)
    with pytest.raises(ValueError, match="only supports main"):
        control.discover(None, tmp_path / "source", "42", branch)
    with pytest.raises(ValueError, match="only supports main"):
        control.publish(None, tmp_path, branch)
    assert not (tmp_path / "source").exists()


@pytest.mark.parametrize("status,publish,settles", [
    ("completed", True, True), ("no_failures", True, True),
    ("diagnosed", True, False), ("blocked", True, False), ("error", True, False), ("", True, False),
    ("completed", False, False),
])
def test_only_settled_publishing_runs_may_mark_their_window_processed(status, publish, settles):
    marker = policy.processed_marker("refs/heads/main", "41-1__42-1", status, publish)
    assert marker == ("auto-improve-source-41-1__42-1" if settles else "")
    with pytest.raises(ValueError, match="only supports main"):
        policy.processed_marker("refs/heads/feature", "41-1__42-1", status, publish)


@pytest.mark.parametrize("event,ref,requested,expected", [
    ("schedule", "refs/heads/main", False, True),
    ("workflow_dispatch", "refs/heads/main", False, False),
    ("workflow_dispatch", "refs/heads/main", True, True),
    ("push", "refs/heads/main", True, None),
    ("workflow_dispatch", "refs/heads/feature", True, None),
    ("schedule", "refs/heads/auto-improve-test/x", False, None),
])
def test_runs_and_publication_are_limited_to_main(event, ref, requested, expected):
    if expected is None:
        with pytest.raises(ValueError):
            policy.execution_policy(event, ref, requested)
    else:
        assert policy.execution_policy(event, ref, requested) == {"publish": expected}


@pytest.mark.parametrize("manifest,expected", [({"status": "completed"}, "auto-improve-source-41-1__42-1"),
                                               ({"status": "blocked"}, ""), (None, "")])
def test_marker_command_reports_whether_the_run_can_settle(tmp_path, monkeypatch, manifest, expected):
    if manifest is not None:
        (tmp_path / "manifest.json").write_text(json.dumps(manifest))
    output = tmp_path / "output"
    monkeypatch.setenv("GITHUB_OUTPUT", str(output))
    monkeypatch.setattr("sys.argv", ["control", "artifact", "--ref", "refs/heads/main", "--identity", "41-1__42-1",
                                    "--publish", "true", "--out", str(tmp_path)])
    assert control.cli() == 0
    assert output.read_text() == f"marker={expected}\n"


def test_workflow_policy_command_needs_no_github_credentials(tmp_path, monkeypatch):
    monkeypatch.delenv("GH_TOKEN", raising=False)
    monkeypatch.delenv("GITHUB_REPOSITORY", raising=False)
    output = tmp_path / "output"
    monkeypatch.setenv("GITHUB_OUTPUT", str(output))
    monkeypatch.setattr("sys.argv", ["control", "policy", "--event", "workflow_dispatch", "--ref", "refs/heads/main"])
    assert control.cli() == 0
    values = dict(line.split("=", 1) for line in output.read_text().splitlines())
    assert values == {"publish": "false"}


def test_driver_rejects_non_main_source_even_when_given_local_artifacts(tmp_path):
    source = tmp_path / "source"
    source.mkdir()
    (source / "source.json").write_text(json.dumps({"run": {"head_branch": "feature"}}))
    with pytest.raises(ValueError, match="only supports main"):
        driver.run(tmp_path, source, tmp_path / "out")
    assert not (tmp_path / "out").exists()


@pytest.mark.parametrize("name,mode", [("../escape", 0), ("/escape", 0), ("link", stat.S_IFLNK | 0o777), ("..\\escape", 0)])
def test_artifact_extraction_rejects_unsafe_entries(tmp_path, name, mode):
    data = io.BytesIO()
    with zipfile.ZipFile(data, "w") as archive:
        info = zipfile.ZipInfo(name)
        info.external_attr = mode << 16
        archive.writestr(info, "bad")
    with pytest.raises(ValueError):
        github.extract_archive(data.getvalue(), tmp_path / "out")
    assert not (tmp_path / "escape").exists()


@pytest.mark.parametrize("suffix", ["", "/v1/"])
def test_review_has_no_mutating_tools_or_publication_credentials(tmp_path, monkeypatch, suffix):
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_AGENT", "claude-code")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "review-model")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "review-key")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_BUDGET_USD", "0.01")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_BASE_URL", "https://gateway.example/anthropic" + suffix)
    monkeypatch.setenv("GH_TOKEN", "never-forward")
    monkeypatch.setenv("BENCHMARK_AGENT_API_KEY", "never-forward-either")
    monkeypatch.setattr(review.shutil, "which", lambda _: "/bin/claude")
    captured = {}
    class Process:
        returncode = 0
        def communicate(self, prompt, timeout):
            return json.dumps({"total_cost_usd": 12.5, "num_turns": 10,
                               "structured_output": AUDIT_OUTPUT}), None
    def popen(command, **kwargs):
        captured.update(command=command, **kwargs)
        return Process()
    monkeypatch.setattr(review.subprocess, "Popen", popen)
    assert review.ask(tmp_path, "audit", review.ISSUE_AUDIT)["verdict"] == "confirmed"
    assert "GH_TOKEN" not in captured["env"] and "BENCHMARK_AGENT_API_KEY" not in captured["env"]
    assert "--max-budget-usd" not in captured["command"]
    assert json.loads((tmp_path / "session-usage.json").read_text())["total_cost_usd"] == 12.5
    assert captured["command"][captured["command"].index("--tools") + 1] == "Read,Grep,Glob"
    assert "--restricted" in captured["command"]
    assert captured["env"]["ANTHROPIC_BASE_URL"] == "https://gateway.example/anthropic"
    assert captured["env"]["ANTHROPIC_API_KEY"] == "review-key"


@pytest.mark.parametrize("returncode,payload", [
    (1, {"type": "result", "is_error": True, "errors": ["Gateway rejected synthetic-key"], "session_id": "private-session"}),
    (0, {"is_error": True, "result": "Gateway rejected synthetic-key"}),
])
def test_review_preserves_stdout_errors_without_leaking_secrets(tmp_path, monkeypatch, returncode, payload):
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_AGENT", "claude-code")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "review-model")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "synthetic-key")
    monkeypatch.setattr(review.shutil, "which", lambda _: "/bin/claude")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_BUDGET_USD", "0.01")
    class Process:
        def communicate(self, *args, **kwargs):
            return json.dumps(payload), None
    proc = Process()
    proc.returncode = returncode
    monkeypatch.setattr(review.subprocess, "Popen", lambda *args, **kwargs: proc)
    with pytest.raises((RuntimeError, ValueError)):
        review.ask(tmp_path, "audit", review.ISSUE_AUDIT)
    saved = (tmp_path / "session-error.log").read_text()
    assert "Gateway rejected" in saved
    assert "synthetic-key" not in saved
    assert "private-session" not in saved


@pytest.fixture
def opencode(tmp_path, monkeypatch):
    monkeypatch.delenv("AUTO_IMPROVE_REVIEW_AGENT", raising=False)
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "provider/DeepSeek-Flash")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "review-only-key")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_BASE_URL", "https://gateway.example/v1/")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MAX_TURNS", "8")
    monkeypatch.setenv("GH_TOKEN", "private-github-token")
    monkeypatch.setenv("BENCHMARK_JUDGE_API_KEY", "private-judge-key")
    executable = tmp_path / "opencode"
    executable.write_text("""#!/usr/bin/env python3
import json, os, sys, time
from pathlib import Path
assert "GH_TOKEN" not in os.environ and "BENCHMARK_JUDGE_API_KEY" not in os.environ
assert "review-only-key" not in str(sys.argv) + os.environ["OPENCODE_CONFIG_CONTENT"]
cfg = json.loads(os.environ["OPENCODE_CONFIG_CONTENT"])
assert cfg["permission"]["*"] == cfg["permission"]["external_directory"] == "deny"
formatting = "--continue" in sys.argv
allowed = {name for name, action in cfg["permission"].items() if action == "allow"}
assert allowed == (set() if formatting else {"read", "grep", "glob"})
if not formatting:
    (Path.home() / "session").touch()
else:
    assert (Path.home() / "session").exists()
assert Path.cwd() not in Path.home().parents and Path.cwd() != Path.home()
assert "verdict" in sys.stdin.read()
events = Path("format.json" if formatting else "events.json")
if formatting and (Path.home() / "formatted").exists():
    events = Path("retry.json")
if formatting:
    (Path.home() / "formatted").touch()
for event in json.loads(events.read_text()):
    if event == "wait":
        time.sleep(30)
    print(json.dumps(event), flush=True)
""")
    executable.chmod(0o700)
    monkeypatch.setenv("AUTO_IMPROVE_OPENCODE", str(executable))
    stage = tmp_path / "stage"
    stage.mkdir()
    return stage


def test_opencode_logs_cli_exit_before_reading_prompt(opencode, monkeypatch):
    monkeypatch.setenv("AUTO_IMPROVE_OPENCODE", "/bin/false")
    # Exceed the pipe capacity so the write cannot finish before the reader exits.
    with pytest.raises(RuntimeError, match="complete answer"):
        review.ask(opencode, "x" * (2 * 1024 * 1024), review.ISSUE_AUDIT, timeout=5)
    assert "complete answer" in (opencode / "session-error.log").read_text()
    assert not (opencode / "response.json").exists()


def test_opencode_rejects_conflicting_verdicts_before_formatting(opencode):
    text = 'First: {"verdict":"confirmed"} Final: {"verdict":"refuted"}'
    events = [{"type": "text", "part": {"text": text}}, {"type": "step_finish", "part": {"reason": "stop"}}]
    (opencode / "events.json").write_text(json.dumps(events))
    with pytest.raises(ValueError, match="conflicting audit verdicts"):
        review.ask(opencode, "audit", review.ISSUE_AUDIT)
    assert not (opencode / "response.json").exists()


@pytest.mark.parametrize("swap", [False, True])
def test_opencode_batch_formatting_preserves_each_verdict_by_id(opencode, swap):
    first = {"finding_id": "finding-1", **AUDIT_OUTPUT}
    second = {**first, "finding_id": "finding-3", "targets": ["a:two"], "verdict": "refuted"}
    schema = review.AuditBatchSchema([first, second])
    original = {"audits": [{**first, "finding_id": "a:one"}, second]}
    corrected = {"audits": [second, first]}
    if swap:
        corrected = {"audits": [{**second, "verdict": "confirmed"}, {**first, "verdict": "refuted"}]}
    for filename, text in [("events", "Result: " + json.dumps(original)),
                           ("format", json.dumps(corrected))]:
        (opencode / f"{filename}.json").write_text(json.dumps([
            {"type": "text", "part": {"text": text}}, {"type": "step_finish", "part": {"reason": "stop"}}]))
    if swap:
        with pytest.raises(ValueError, match="changed the audit verdict"):
            review.ask(opencode, "audit", schema)
    else:
        assert review.ask(opencode, "audit", schema) == corrected


def test_opencode_uses_only_the_completed_final_step(opencode):
    events = [{"type": "step_start"}, {"type": "text", "part": {"text": "Inspecting source"}},
              {"type": "step_finish", "part": {"reason": "tool-calls", "tokens": {"input": 12}}},
              {"type": "step_start"}, {"type": "text", "part": {"text": json.dumps(AUDIT_OUTPUT)}},
              {"type": "step_finish", "part": {"reason": "stop", "tokens": {"input": 24, "output": 8}}}]
    (opencode / "events.json").write_text(json.dumps(events))
    assert review.ask(opencode, "audit", review.ISSUE_AUDIT) == AUDIT_OUTPUT
    usage = json.loads((opencode / "session-usage.json").read_text())
    assert (usage["num_turns"], usage["input_tokens"], usage["output_tokens"]) == (2, 36, 8)


@pytest.mark.parametrize("initial,answer,error", [
    ("Reached step limit. Summary follows.", json.dumps(AUDIT_OUTPUT), None),
    ('{"verdict":"confirmed"}', json.dumps(AUDIT_OUTPUT), None),
    ('{"verdict":"refuted"}', json.dumps(AUDIT_OUTPUT), "changed the audit verdict"),
    ('Result: {"verdict":"refuted"} End.', json.dumps(AUDIT_OUTPUT), "changed the audit verdict"),
    ('Result: {"verdict":"confirmed"} End.', json.dumps(AUDIT_OUTPUT), None),
    ('Example: {"verdict":"unknown"} Result: {"verdict":"insufficient_evidence"}',
     json.dumps(AUDIT_OUTPUT), "changed the audit verdict"),
    (json.dumps({**AUDIT_OUTPUT, "model_dependent": "yes"}), json.dumps(AUDIT_OUTPUT), None),
    ("Summary", "Still prose", "JSON"),
    ('{"verdict":"confirmed"}', "{}", "fields"),
], ids=["prose", "missing-fields", "changed-verdict", "wrapped-changed", "wrapped-preserved",
        "wrapped-after-invalid", "wrong-type", "still-prose", "still-incomplete"])
def test_opencode_reformats_invalid_output_without_tools(opencode, initial, answer, error):
    done = {"type": "step_finish", "part": {"reason": "stop"}}
    events = [{"type": "step_finish", "part": {"reason": "tool-calls"}}] * 5
    events += [{"type": "text", "part": {"text": initial}}, done]
    (opencode / "events.json").write_text(json.dumps(events))
    (opencode / "format.json").write_text(json.dumps([{"type": "text", "part": {"text": answer}}, done]))
    if error:
        with pytest.raises(ValueError, match=error):
            review.ask(opencode, "audit", review.ISSUE_AUDIT)
        assert not (opencode / "response.json").exists()
    else:
        assert review.ask(opencode, "audit", review.ISSUE_AUDIT) == AUDIT_OUTPUT
    assert json.loads((opencode / "session-usage.json").read_text())["num_turns"] == 7


@pytest.mark.parametrize("reason,final_reason", [
    ("length", "stop"), ("tool-calls", "stop"), ("length", "length"), ("tool-calls", "tool-calls"),
])
def test_opencode_recovers_interrupted_formatting_within_budget(opencode, reason, final_reason):
    def step(text, finish):
        return [{"type": "step_start"}, {"type": "text", "part": {"text": text}},
                {"type": "step_finish", "part": {"reason": finish}}]

    events = [{"type": "step_finish", "part": {"reason": "tool-calls"}}] * 5
    events += step('{"verdict":"confirmed"}', "stop")
    (opencode / "events.json").write_text(json.dumps(events))
    interrupted = step(json.dumps({**AUDIT_OUTPUT, "verdict": "refuted"}), reason)
    final = step(json.dumps(AUDIT_OUTPUT), final_reason)
    if final_reason != "stop":
        final.append("wait")
    if reason == "tool-calls":
        interrupted += final  # The CLI automatically continues after a denied tool call.
    else:
        (opencode / "retry.json").write_text(json.dumps(final))
    (opencode / "format.json").write_text(json.dumps(interrupted))
    if final_reason == "stop":
        assert review.ask(opencode, "audit", review.ISSUE_AUDIT, timeout=5) == AUDIT_OUTPUT
    else:
        with pytest.raises(RuntimeError, match=final_reason):
            review.ask(opencode, "audit", review.ISSUE_AUDIT, timeout=5)
        assert not (opencode / "response.json").exists()
    usage = json.loads((opencode / "session-usage.json").read_text())
    assert usage["num_turns"] == 8
    assert usage["format_finish_reasons"] == [reason, final_reason]


@pytest.mark.parametrize("events,error", [
    ([{"type": "error", "error": {"data": {"statusCode": 401, "message": "private provider response"}}}], "HTTP 401"),
    ([{"type": "text", "part": {"text": json.dumps(AUDIT_OUTPUT)}},
      {"type": "step_finish", "part": {"reason": "length"}}], "complete answer"),
    ([{"type": "step_finish", "part": {"reason": "tool-calls"}}] * 8 + ["wait"], "turn limit"),
    (["wait"], "timed out"),
])
def test_opencode_rejects_incomplete_and_invalid_sessions(opencode, events, error):
    (opencode / "events.json").write_text(json.dumps(events))
    with pytest.raises((RuntimeError, ValueError, TimeoutError), match=error):
        review.ask(opencode, "audit", review.ISSUE_AUDIT, timeout=0.15 if error == "timed out" else 5)
    assert not (opencode / "response.json").exists()
    assert "private provider response" not in (opencode / "session-error.log").read_text()


@pytest.fixture
def chat_review(tmp_path, monkeypatch):
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_AGENT", "chat-completions")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "review-model")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "synthetic-review-key")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_BASE_URL", "https://gateway.example/v1/")
    monkeypatch.setenv("BENCHMARK_JUDGE_API_KEY", "judge-only")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MAX_TURNS", "8")
    stage = tmp_path / "stage"
    stage.mkdir()
    (stage / "input.json").write_text('{"task": "case-41"}')
    (tmp_path / "private").write_text("outside-secret")
    (stage / "link").symlink_to(tmp_path / "private")
    replies, requests = [], []

    async def send(self, request, **kwargs):
        assert str(request.url) == "https://gateway.example/v1/chat/completions"
        assert request.headers["authorization"] == "Bearer synthetic-review-key"
        assert b"judge-only" not in request.content and b"outside-secret" not in request.content
        requests.append(json.loads(request.content))
        reply = replies.pop(0)
        if reply is None:
            await asyncio.sleep(5)
        if isinstance(reply, int):
            return httpx.Response(reply, request=request, text="synthetic-review-key")
        return httpx.Response(200, request=request, json={
            "choices": [{"message": {"content": json.dumps(reply)},
                         "finish_reason": "length" if reply == "truncated" else "stop"}]})

    monkeypatch.setattr(httpx.AsyncClient, "send", send)
    return stage, replies, requests


def test_chat_review_reads_only_staged_files_and_validates_result(chat_review):
    stage, replies, requests = chat_review
    (stage / "src").mkdir()
    (stage / "src/example.go").write_text("func example() {}")
    (stage / "screen.png").write_bytes(b"synthetic image")
    replies.extend([{"requests": [{"read": "input.json"}, {"read": "../private"}, {"read": "link"},
                                  {"glob": "src/*"}, {"grep": "example"}, {"read": "screen.png"}]},
                    AUDIT_OUTPUT])
    assert review.ask(stage, "audit", review.ISSUE_AUDIT) == AUDIT_OUTPUT
    evidence = requests[1]["messages"][-1]["content"]
    assert "case-41" in str(evidence) and "src/example.go" in str(evidence) and "func example()" in str(evidence)
    assert any(part.get("image_url", {}).get("url", "").startswith("data:image/png;base64,") for part in evidence)
    assert json.loads((stage / "session-usage.json").read_text())["num_turns"] == 2


def test_chat_review_retains_task_when_older_evidence_expires(chat_review, monkeypatch):
    from ci.auto_improve import chat_review as backend
    monkeypatch.setattr(backend, "MAX_TEXT", 1800)
    stage, replies, requests = chat_review
    (stage / "trace").write_text("a" * 1000)
    (stage / "details").write_text("b" * 1000)
    result = {"summary": "no finding", "clusters": [], "evaluation_issues": [], "insufficient_evidence": []}
    replies.extend([{"requests": [{"read": "trace"}]}, {"requests": [{"read": "details"}]}, result])
    assert review.ask(stage, "diagnose", review.DIAGNOSIS) == result
    last = requests[-1]["messages"]
    assert [m["role"] for m in last] == ["system", "user", "assistant", "user"]
    assert "case-41" in last[1]["content"]
    assert "a" * 1000 not in str(last) and "b" * 1000 in str(last)


def test_chat_review_retries_transient_gateway_failure_without_losing_evidence(chat_review):
    stage, replies, requests = chat_review
    replies.extend([{"requests": [{"read": "input.json"}]}, 503, AUDIT_OUTPUT])
    assert review.ask(stage, "audit", review.ISSUE_AUDIT) == AUDIT_OUTPUT
    assert requests[1] == requests[2]
    assert json.loads((stage / "session-usage.json").read_text())["num_turns"] == 2


def test_chat_review_discards_truncated_answer_and_increases_budget(chat_review, monkeypatch):
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "provider/DeepSeek-Flash")
    stage, replies, requests = chat_review
    replies.extend(["truncated", AUDIT_OUTPUT])
    assert review.ask(stage, "audit", review.ISSUE_AUDIT) == AUDIT_OUTPUT
    assert requests[1]["max_tokens"] > requests[0]["max_tokens"]
    assert requests[1]["messages"] == requests[0]["messages"]


def test_chat_review_deadline_cancels_pending_request(chat_review):
    stage, replies, _ = chat_review
    replies.append(None)
    with pytest.raises(TimeoutError, match="timed out"):
        review.ask(stage, "audit", review.ISSUE_AUDIT, timeout=0.1)
    assert not (stage / "response.json").exists()


@pytest.mark.parametrize("reply,error", [(401, "401"), ({"verdict": "confirmed"}, "fields"),
                                          ({"requests": [{"read": "input.json"}]}, "turn")])
def test_chat_review_fails_closed(chat_review, reply, error):
    stage, replies, requests = chat_review
    replies.extend([reply] * 8)
    with pytest.raises((RuntimeError, ValueError), match=error):
        review.ask(stage, "audit", review.ISSUE_AUDIT)
    assert len(requests) == (8 if error == "turn" else 1)
    assert not (stage / "response.json").exists()
    assert "synthetic-review-key" not in (stage / "session-error.log").read_text()


def test_failure_evidence_uses_source_rubric_and_keeps_unknown_tasks(tmp_path):
    run = tmp_path / "benchmark/runs/ci-42-1-phone"
    run.mkdir(parents=True)
    (run / "manifest.json").write_text(json.dumps({"metrics_k": 1, "agent_model": "old-model"}))
    (run / "suite.json").write_text(json.dumps({"tasks": [{"id": "tap", "rubric": ["original rule"]}]}))
    (run / "results.jsonl").write_text(json.dumps({"task_id": "tap", "attempt": 1, "status": "failed"}) + "\n")
    failures, warnings = evidence.source_failures_window(tmp_path, [("42", "1")], {})
    assert not warnings
    assert failures[0]["observations"][0]["task"]["rubric"] == ["original rule"]
    assert failures[0]["observations"][0]["current_task"] is None


def test_benchmark_environment_excludes_review_and_github_secrets(monkeypatch):
    monkeypatch.setenv("GH_TOKEN", "secret")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "secret")
    monkeypatch.setenv("BENCHMARK_AGENT_API_KEY", "benchmark-only")
    env = execution.benchmark_environment()
    assert "GH_TOKEN" not in env and "AUTO_IMPROVE_REVIEW_API_KEY" not in env
    assert env["BENCHMARK_AGENT_API_KEY"] == "benchmark-only"


def test_review_workspace_does_not_copy_paths_from_untrusted_payload(tmp_path):
    outside = tmp_path / "outside"
    outside.mkdir()
    (outside / "secret").write_text("private")
    out = tmp_path / "output"
    out.mkdir()
    stage = driver.workspace(out, "review", tmp_path,
                             {"evidence": str(outside), "pre_image": str(outside / "secret")}, include_code=False)
    assert not (stage / "images").exists()
    assert not (stage / "attempts").exists()


@pytest.mark.parametrize("costs,total,measured,complete", [
    ([1.25, 2.5], 3.75, 2, True), ([None, 2.5], 2.5, 1, False),
    ([None], None, 0, False), ([False, -1, float('nan')], None, 0, False),
])
def test_cost_reporting_distinguishes_missing_prices_from_zero(costs, total, measured, complete):
    result = policy.review_cost_summary([{"total_cost_usd": cost} for cost in costs])
    assert result == {"estimated_cost_usd": total, "measured_sessions": measured,
                      "total_sessions": len(costs), "complete": complete}


def test_diagnosis_index_keeps_large_evidence_in_addressable_files(tmp_path):
    failed = {**observation("41-1"), "repeat": 1, "task_prompt": "Save the note",
              "metrics": {"error": "long " * 2000},
              "rubric": [{"id": "saved", "verdict": "no", "reason": "missing"}],
              "judge": {"overall_notes": "Nothing saved"}, "history": {"messages": ["detail " * 10000]},
              "hard_assertion_failures": [{"id": "required_tools", "actual": "no save"}],
              "trace": {"final_response": "I forgot", "tool_calls": [
                  {"step": 1, "tool": "read", "input": {"data": "inner " * 10000}},
                  {"step": 2, "tool": "shell", "is_error": True, "device_cli_calls": [
                      {"tool": "screenshot"}, {"tool": "touch_gesture", "not_dispatched": True}]}]}}
    payload = {"failures": [{"key": "a:one", "failure_count": 1, "run_count": 2,
                             "observations": [failed, observation("42-1", success=True)]}],
               "history": {"runs": [{"id": i, "details": "history " * 1000} for i in range(100)]},
               "feedback": [], "configuration": {"model": "test"}}
    stage = driver.workspace(tmp_path, "diagnosis", tmp_path, payload, include_code=False)
    index = json.loads((stage / "input.json").read_text())
    assert (stage / "input.json").stat().st_size < 10000
    entry = index["failures"][0]
    first, second = entry["observations"]
    assert first["rubric"] == failed["rubric"] and first["judge_notes"] == "Nothing saved"
    assert first["hard_assertion_failures"] == failed["hard_assertion_failures"]
    assert first["detail_only"] == ["error"] and "error" not in first
    assert first["task_prompt"] == "Save the note" and first["final_response"] == "I forgot"
    assert first["tool_sequence"] == ["1: read", "2: shell [error] (screenshot, touch_gesture [not dispatched])"]
    assert second["status"] == "passed" and "tool_sequence" not in second
    assert json.loads((stage / entry["detail_file"]).read_text()) == payload["failures"][0]
    assert json.loads((stage / index["history"]["detail_file"]).read_text()) == payload["history"]


def test_raw_artifact_paths_cannot_escape_run(tmp_path):
    run = tmp_path / "benchmark/runs/ci-42-1-a"
    run.mkdir(parents=True)
    (run / "manifest.json").write_text('{}')
    (run / "results.jsonl").write_text(json.dumps({"task_id": "../../other", "status": "failed", "attempt": 1}))
    failures, warnings = evidence.source_failures_window(tmp_path, [("42", "1")], {})
    assert not failures
    assert warnings


def test_judge_errors_are_rejudged_without_rerunning_the_agent(tmp_path, monkeypatch):
    import time
    import runner.rejudge as rejudge
    run = tmp_path / "run"
    run.mkdir()
    executed = {"task_id": "t", "attempt": 1, "status": "judge_error", "final": "agent output",
                "metrics": {"agent_eligible": False, "judge_error": "connection reset"}}
    (run / "results.jsonl").write_text(json.dumps(executed) + "\n")
    outcomes = iter(["judge_error", "passed"])
    calls = []
    def fake_rejudge(path, model, base_url, *, judge_api_key_env, only_judge_errors):
        calls.append((model, judge_api_key_env, only_judge_errors))
        row = json.loads((path / "results.jsonl").read_text())
        row["status"] = next(outcomes)
        (path / "results.rejudged.jsonl").write_text(json.dumps(row) + "\n")
    monkeypatch.setenv("BENCHMARK_JUDGE_MODEL", "same-judge")
    monkeypatch.setattr(rejudge, "rejudge_run", fake_rejudge)
    monkeypatch.setattr(execution.time, "sleep", lambda _: None)
    execution.rejudge_transient_errors(run, deadline=time.monotonic() + 3600, delays=(0, 0, 0))
    assert calls == [("same-judge", "BENCHMARK_JUDGE_API_KEY", True)] * 2
    result = json.loads((run / "results.jsonl").read_text())
    assert result["status"] == "passed" and result["final"] == "agent output"
    assert json.loads((run / "results.original.jsonl").read_text()) == executed
    # Too little time left keeps the judge_error row, which the comparison gate rejects.
    (run / "results.jsonl").write_text(json.dumps(executed) + "\n")
    calls.clear()
    execution.rejudge_transient_errors(run, deadline=time.monotonic() + 10, delays=(0,))
    assert not calls and json.loads((run / "results.jsonl").read_text())["status"] == "judge_error"


def write_run(run, status, *, report=True):
    """A one-task run with the artifacts run_case checks for completeness."""
    run.mkdir(parents=True, exist_ok=True)
    counts = {"passed": 0, "failed": 0, "skipped": 0, "judge_error": 0, "timeout": 0, status: 1}
    (run / "manifest.json").write_text(json.dumps({"totals": {"tasks": 1, **counts},
                                                   "planned_task_attempts": [{"task_id": "t", "attempt": 1}]}))
    (run / "results.jsonl").write_text(json.dumps({"task_id": "t", "attempt": 1, "status": status, "metrics": {}}) + "\n")
    (run / "metrics.json").write_text("{}")
    for name in ("summary.md",) + (("report.html",) if report else ()):
        (run / name).write_text("x")


@pytest.mark.parametrize("exit_code,status,report,accepted", [
    (1, "judge_error", True, True),
    (1, "judge_error", False, False),
    (143, "judge_error", True, False),
    (1, "timeout", True, False),
    (1, "failed", True, False),
])
def test_only_a_complete_judge_error_run_survives_a_failed_runner_exit(tmp_path, monkeypatch, exit_code, status,
                                                                      report, accepted):
    from ci.plan import Catalog, SuiteCase
    root = tmp_path / "root"
    monkeypatch.setattr(execution, "load_catalog", lambda **_: Catalog((SuiteCase("case", "suite.json", "isolated"),)))
    def fake_command(args, **kwargs):
        write_run(root / "benchmark/runs" / args[4], status, report=report)
        raise execution.CommandFailed(exit_code, kwargs["log"])
    monkeypatch.setattr(execution, "command", fake_command)
    monkeypatch.setattr(execution, "rejudge_transient_errors", lambda run, **kwargs: None)
    run = lambda: execution.run_task(root, "case:t", 1, "image", tmp_path / "out", deadline=time.monotonic() + 3600)
    if accepted:
        assert run()["status"] == "judge_error"
    else:
        # A cancellation, a missing report, or any other failure is never read as a result.
        with pytest.raises(execution.CommandFailed):
            run()


@pytest.mark.parametrize("failure", [None, "timeout", "cancel_during_rejudge"])
def test_run_task_rejudges_only_completed_runs_and_propagates_cancellation(tmp_path, monkeypatch, failure):
    from ci.plan import Catalog, SuiteCase
    root = tmp_path / "root"
    run_dir = root / "benchmark/runs"
    monkeypatch.setattr(execution, "load_catalog", lambda **_: Catalog((SuiteCase("case", "suite.json", "isolated"),)))
    def fake_command(*args, **kwargs):
        run = next(iter(run_dir.glob("*")), None) or run_dir / args[0][4]
        run.mkdir(parents=True, exist_ok=True)
        (run / "results.jsonl").write_text(json.dumps({"task_id": "t", "status": "judge_error"}) + "\n")
        if failure == "timeout":
            raise TimeoutError("runner timed out")
    rejudged = []
    def fake_rejudge(run, **kwargs):
        rejudged.append(run)
        if failure == "cancel_during_rejudge":
            raise InterruptedError("Workflow interrupted by signal 15")
    monkeypatch.setattr(execution, "command", fake_command)
    monkeypatch.setattr(execution, "rejudge_transient_errors", fake_rejudge)
    out = tmp_path / "out"
    expected = {None: None, "timeout": TimeoutError, "cancel_during_rejudge": InterruptedError}[failure]
    if expected:
        with pytest.raises(expected):
            execution.run_task(root, "case:t", 1, "image", out, deadline=time.monotonic() + 3600)
    else:
        assert execution.run_task(root, "case:t", 1, "image", out, deadline=time.monotonic() + 3600)["task_id"] == "t"
    # A timed-out run is retained as evidence but never waits for a rejudge.
    assert len(rejudged) == (0 if failure == "timeout" else 1)
    assert (out / "evidence/results.jsonl").is_file() and not (out / "rejudge-error.log").exists()


def test_evidence_redaction_keeps_json_valid(tmp_path, monkeypatch):
    run, out = tmp_path / "run", tmp_path / "out"
    run.mkdir()
    secret = 'secret-with-"quotes"'
    monkeypatch.setenv("BENCHMARK_AGENT_API_KEY", secret)
    value = {"task_id": "test", "metrics": {"error": f"Provider rejected {secret}"}, "token": secret}
    (run / "results.jsonl").write_text(json.dumps(value) + "\n")
    execution.retain_evidence(run, out)
    result = json.loads((out / "results.jsonl").read_text())
    assert result["token"] == "[REDACTED]"
    assert secret not in result["metrics"]["error"]


@pytest.mark.parametrize("change", [{"verdict": "likely"}, {"code_locations": "src/a.go"}, {"extra": True}])
def test_review_contract_rejects_values_outside_the_schema(change):
    review.validate_output(AUDIT_OUTPUT, review.ISSUE_AUDIT)
    with pytest.raises(ValueError):
        review.validate_output({**AUDIT_OUTPUT, **change}, review.ISSUE_AUDIT)


@pytest.mark.parametrize("nested", [False, True])
def test_discovery_normalizes_artifact_root(tmp_path, monkeypatch, nested):
    class API:
        def discover(self, *args, **kwargs):
            return {"identity": "40-1__41-1__42-1", "sources": [
                {"artifact": {"id": i}, "identity": f"{i}-1", "run": {"id": i}} for i in (40, 41, 42)]}
        def download(self, artifact, destination):
            root = destination / "benchmark" if nested else destination
            # Run 40 failed before any task ran, so its artifact holds only the dashboard.
            if artifact["id"] != 40:
                (root / "runs" / f"ci-{artifact['id']}-1-a").mkdir(parents=True)
            root.mkdir(parents=True, exist_ok=True)
            (root / "dashboard-data.json").write_text(json.dumps({"history": [artifact["id"]]}))
        def issues(self):
            return []
        def pages(self, *args, **kwargs):
            return []
        def auto_improve_artifacts(self, cutoff):
            return []
    out = tmp_path / "source"
    result = control.discover(API(), out, "", "main")
    assert result["identity"] == "40-1__41-1__42-1" and result["empty_artifacts"] == ["40-1"]
    assert sorted(p.name for p in (out / "benchmark/runs").iterdir()) == ["ci-41-1-a", "ci-42-1-a"]
    assert json.loads((out / "history.json").read_text()) == {"history": [42]}


def cluster(**overrides):
    base = {"title": "Saves one-off plans", "cause": "Admission accepts dated plans",
            "recheck": {"kind": "none", "target": "", "reason": ""},
            "judge_review": "supported", "fix_target": "go_code", "symptom": {"kind": "none", "pattern": ""},
            "targets": ["a:one"], "source_paths": ["src/agent/memory.go"], "evidence": ["trace step 2"]}
    return {**base, **overrides}


def rerun_cluster(kind="competing_causes", target="a:one", **overrides):
    return cluster(recheck={"kind": kind, "target": target, "reason": "Check whether admission rejects the plan"},
                   **overrides)


def observation(source, success=False, eligible=True):
    return {"source": source, "status": "passed" if success else "failed", "agent_eligible": eligible,
            "metrics": {"success": success, "agent_eligible": eligible},
            "trace": {"tool_calls": [{"name": "save_memory"}]},
            "manifest": {"agent_model": "m2" if success else "m1"}}


def analyze(tmp_path, monkeypatch, clusters, *, outcome="failed", audit=None, feedback=(), evaluation_issues=(),
            failing_runs=2, eligible=True, run_error=None, max_issues=None, insufficient=None, daily_statuses=None,
            diagnosis_turns=None, followup=None, extra_tasks=(), environment="isolated", configured=True):
    """Run the driver on a synthetic two-day window with mocked model sessions and task runs."""
    for kind in ("AGENT", "JUDGE"):
        for field in ("MODEL", "PROVIDER", "BASE_URL", "API_KEY"):
            if configured:
                monkeypatch.setenv(f"BENCHMARK_{kind}_{field}", "synthetic")
            else:
                monkeypatch.delenv(f"BENCHMARK_{kind}_{field}", raising=False)
    monkeypatch.setenv("GITHUB_REF", "refs/heads/main")
    monkeypatch.setenv("GITHUB_REPOSITORY", "o/r")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_AGENT", "opencode")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MODEL", "test-model")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_API_KEY", "synthetic-review-key")
    monkeypatch.setenv("AUTO_IMPROVE_REVIEW_MAX_TURNS", "48")
    if max_issues is not None:
        monkeypatch.setenv("AUTO_IMPROVE_MAX_ISSUES", str(max_issues))
    repo, source, out = tmp_path / "repo", tmp_path / "source", tmp_path / "out"
    repo.mkdir(); source.mkdir()
    (source / "source.json").write_text(json.dumps({"empty_artifacts": ["40-1"], "sources": [
        {"run": {"id": i, "run_attempt": 1, "head_sha": "s", "head_branch": "main",
                 "created_at": f"2026-11-{i - 31:02d}T18:00:00Z"}} for i in (40, 41, 42)]}))
    (source / "feedback.json").write_text(json.dumps(list(feedback)))
    keys = sorted({"a:one", *extra_tasks, *(t for c in clusters for t in c["targets"] if not t.startswith("z:"))})
    tasks = {k: {"case_id": k.split(":")[0], "environment": environment, "runnable": True,
                 "suite": "suites/memory_v1.json", "task": {"id": k.split(":")[1]}} for k in keys}
    failures = [{"key": k, "run_count": 2,
                 "observations": [observation(s, eligible=eligible) for s in ("41-1", "42-1")[:failing_runs]]
                 + [observation(s, success=True) for s in ("41-1", "42-1")[failing_runs:]]} for k in keys]
    runs = []
    analyze.rejudge = []
    def run_task(root, key, repeat, image, directory, **kwargs):
        runs.append(key)
        analyze.rejudge.append(kwargs["rejudge"])
        if run_error:
            raise run_error
        trace = directory / "evidence/tasks" / key.split(":")[1] / "trace.json"
        trace.parent.mkdir(parents=True)
        trace.write_text(json.dumps({"tool_results": []}))
        status = {"failed": row(1, False), "passed": row(1), "judge_error": {"status": "judge_error", "metrics": {}}}[outcome]
        return {**status, "task_id": key.split(":")[1], "evidence": str(directory / "evidence")}
    def ask(stage, *args, max_turns, **kwargs):
        payload = json.loads((stage / "input.json").read_text())
        if stage.name == "diagnosis-followup":
            assert followup is not None
            (stage / "session-usage.json").write_text(json.dumps({"num_turns": 5}))
            return followup(payload, max_turns)
        assert max_turns == 48
        if stage.name == "diagnosis":
            if diagnosis_turns is not None:
                (stage / "session-usage.json").write_text(json.dumps({"num_turns": diagnosis_turns}))
            accounted = {t for c in clusters for t in c["targets"]} | set(evaluation_issues)
            rest = [{"task": t, "reason": "No common cause", "detail_file": f"details/failure-{i:03d}.json"}
                    for i, t in enumerate(keys, 1) if t not in accounted]
            return {"summary": "Window summary", "clusters": clusters,
                    "insufficient_evidence": rest if insufficient is None else insufficient,
                    "evaluation_issues": [{"task": t, "kind": "evaluator", "reason": "r",
                                           "evidence": ["details/failure-001.json"]} for t in evaluation_issues]}
        details = {f["key"]: f["detail_file"] for f in payload["failures"]}
        entries = []
        for item in payload["findings"]:
            # Like a real auditor, cite the staged fresh attempt and the batch's historical detail files.
            targets = (audit or {}).get("targets", item["targets"]) if not callable(audit) else item["targets"]
            cited = [f"{details[t]}: 2/2 failures" for t in targets if t in details]
            for key, attempt in item["reproduction"].items():
                if attempt["evidence"]:
                    path = f"{attempt['evidence']}/tasks/{key.split(':')[1]}/trace.json"
                    assert (stage / path).is_file()
                    cited.append(f"{path}: saved once")
            entry = {**AUDIT_OUTPUT, "finding_id": item["finding_id"], "targets": targets, "evidence": cited}
            entries.append(entry if callable(audit) else {**entry, **(audit or {})})
        return {"audits": audit(entries) if callable(audit) else entries}
    monkeypatch.setattr(driver, "git", lambda *a: "0123456789abcdef")
    monkeypatch.setattr(driver, "tracked_files", lambda _repo: {"src/agent/memory.go", "benchmark/runner/judge.py"})
    monkeypatch.setattr(driver.evidence, "catalog_tasks", lambda _repo: tasks)
    if daily_statuses is None:
        monkeypatch.setattr(driver.evidence, "source_failures_window", lambda *a, **k: (failures, []))
    else:
        for number, status in enumerate(daily_statuses, 41):
            run = source / f"benchmark/runs/ci-{number}-1-a"
            run.mkdir(parents=True)
            (run / "manifest.json").write_text("{}")
            (run / "results.jsonl").write_text(json.dumps({"task_id": "one", "status": status}) + "\n")
    monkeypatch.setattr(review, "stage_code", lambda *a, **k: None)
    monkeypatch.setattr("ci.auto_improve.opencode_review.ask", ask)
    monkeypatch.setattr(driver.execution, "prepare", lambda *a, **k: None)
    monkeypatch.setattr(driver.execution, "remove_images", lambda images: None)
    monkeypatch.setattr(driver.execution, "run_task", run_task)
    state = driver.run(repo, source, out)
    drafts = json.loads((out / "issues.json").read_text()) if (out / "issues.json").is_file() else []
    return state, drafts, runs, out


@pytest.mark.parametrize("other", ["judge_error", "passed", "failed"])
def test_only_retained_daily_runs_appear_in_issues(tmp_path, monkeypatch, other):
    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [rerun_cluster()], daily_statuses=["judge_error", other])
    assert sum(state["excluded_judge_errors"].values()) == (2 if other == "judge_error" else 1)
    if other == "failed":
        [draft] = drafts
        assert "| 1/1 | yes |" in draft["body"] and "failed in 1/1 daily runs" in draft["observation"]
        assert state["diagnosis_coverage"]["reviewed"] == 1
    else:
        assert state["status"] == "no_failures" and not drafts and not runs
        assert not (out / "diagnosis.json").exists()


@pytest.mark.parametrize("clusters,insufficient", [
    ([], []),
    ([], [{"task": "a:one", "reason": "Unclear", "detail_file": "details/failure-002.json"}]),
    ([cluster()], [{"task": "z:invented", "reason": "Unclear", "detail_file": "details/failure-001.json"}]),
    ([cluster(source_paths=[])], []),
])
def test_unusable_diagnosis_cannot_publish_or_settle(tmp_path, monkeypatch, clusters, insufficient):
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, clusters, insufficient=insufficient)
    assert state["status"] == "blocked" and not runs and not drafts
    coverage = state["diagnosis_coverage"]
    assert coverage["missing"] == ["a:one"] or coverage["unexpected"] == ["z:invented"]
    assert not policy.processed_marker("refs/heads/main", "41-1", state["status"], publish=True)


@pytest.mark.parametrize("turns", [None, 0, 41, 48])
def test_partial_diagnosis_retains_confirmed_drafts_without_extra_budget(tmp_path, monkeypatch, turns):
    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [cluster(targets=["a:two"])],
                                       insufficient=[], diagnosis_turns=turns)
    assert state["status"] == "partial" and not runs
    assert [d["key"]["targets"] for d in drafts] == [["a:two"]]
    assert state["diagnosis_coverage"]["missing"] == ["a:one"]
    assert "a:one" in (out / "summary.md").read_text()
    assert not policy.processed_marker("refs/heads/main", state["source"], state["status"], publish=True)


def test_followup_reviews_only_missing_tasks_and_uses_its_own_detail_index(tmp_path, monkeypatch):
    def followup(payload, max_turns):
        assert max_turns == 14
        assert [f["key"] for f in payload["failures"]] == ["a:three", "a:two"]
        assert [i["number"] for i in payload["existing_issues"]] == [8]
        task = payload["failures"][0]
        return {"summary": "Checked missing tasks", "clusters": [cluster(targets=["a:two"])],
                "evaluation_issues": [], "insufficient_evidence": [
                    {"task": task["key"], "detail_file": task["detail_file"], "reason": "No shared cause"}]}

    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [cluster()], extra_tasks=["a:two", "a:three"],
                                       insufficient=[], diagnosis_turns=34, followup=followup,
                                       feedback=[issue(7, ["a:one"]), issue(8, ["a:two"])])
    assert state["status"] == "completed" and not runs
    assert {d["number"] for d in drafts} == {7, 8}
    assert state["diagnosis_coverage"]["reviewed"] == 3 and not state["diagnosis_coverage"]["missing"]
    assert sum(u.get("num_turns", 0) for u in state["review_usage"]) == 39
    assert (out / "diagnosis-followup.json").is_file()
    assert policy.processed_marker("refs/heads/main", state["source"], state["status"], publish=True)


def test_followup_cannot_override_an_evaluator_attribution(tmp_path, monkeypatch):
    def followup(payload, max_turns):
        return {"summary": "Agent defect", "clusters": [cluster(targets=["a:two"])],
                "evaluation_issues": [], "insufficient_evidence": []}
    # The first evaluation cites the wrong detail file. It needs review but still excludes agent attribution.
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [cluster()], extra_tasks=["a:two"],
                                      evaluation_issues=["a:two"], diagnosis_turns=34, followup=followup)
    assert not runs and [d["key"]["targets"] for d in drafts] == [["a:one"]]
    assert state["diagnosis_coverage"]["missing"] == ["a:two"]


@pytest.mark.parametrize("result", ["timeout", "malformed", "empty", "out-of-scope", "invalid-citation"])
def test_unsuccessful_followup_cannot_discard_or_duplicate_valid_drafts(tmp_path, monkeypatch, result):
    def followup(payload, max_turns):
        if result == "timeout":
            raise TimeoutError("Timed out with synthetic-review-key")
        if result == "malformed":
            return {}
        return {"summary": "No further evidence", "evaluation_issues": [],
                "clusters": [cluster(targets=["a:one", "a:two"])] if result == "out-of-scope" else [],
                "insufficient_evidence": [{"task": "a:two", "detail_file": "details/failure-002.json",
                                           "reason": "Unclear"}] if result == "invalid-citation" else []}

    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [cluster()], insufficient=[], extra_tasks=["a:two"],
                                       diagnosis_turns=34, followup=followup)
    assert state["status"] == "partial" and not runs
    assert [d["key"]["targets"] for d in drafts] == [["a:one"]]
    assert state["diagnosis_coverage"]["missing"] == ["a:two"]
    assert "synthetic-review-key" not in (out / "summary.md").read_text()


def test_failed_audit_keeps_other_confirmed_drafts(tmp_path, monkeypatch):
    monkeypatch.setattr(driver, "AUDIT_BATCH_SIZE", 1)
    def audit(entries):
        if entries[0]["targets"] == ["a:two"]:
            raise RuntimeError("Review interrupted by gateway")
        return entries
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster(), cluster(targets=["a:two"])], audit=audit)
    assert state["status"] == "blocked"
    assert [f["status"] for f in state["findings"]] == ["issue_ready", "audit_error"]
    assert [d["key"]["targets"] for d in drafts] == [["a:one"]]


def test_daily_findings_share_one_audit_without_a_daemon_or_benchmark_keys(tmp_path, monkeypatch):
    def audit(entries):
        assert {r["finding_id"] for r in entries} == {"finding-1", "finding-2"}
        return list(reversed(entries))
    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [cluster(), cluster(targets=["a:two"])],
                                       configured=False, audit=audit, failing_runs=1)
    assert state["status"] == "completed" and not runs
    assert len({f["audit_batch"] for f in state["findings"]}) == 1
    assert len(drafts) == 2 and not (out / "build").exists()
    for draft in drafts:
        [target] = draft["key"]["targets"]
        assert f"daily-run observations of {target}" in draft["body"]
        assert "not run" in draft["body"] and "not rerun" in draft["observation"]
        assert "this runner cannot execute" not in draft["body"]
        assert "/actions/runs/41/attempts/1" in draft["body"] and "/actions/runs/40/" not in draft["body"]


def test_audit_schema_allows_only_the_current_batch_ids():
    def schema(*numbers):
        candidates = [{"finding_id": f"finding-{n}", "targets": [f"a:{n}"]} for n in numbers]
        return review.AuditBatchSchema(candidates)
    first, second = schema(1, 3), schema(4)
    verdict = {"audits": [{**AUDIT_OUTPUT, "finding_id": "finding-3"}]}
    review.validate_output(verdict, first)
    with pytest.raises(ValueError, match="finding_id"):
        review.validate_output(verdict, second)
    with pytest.raises(ValueError, match="finding_id"):
        review.validate_output({"audits": [{**AUDIT_OUTPUT, "finding_id": "a:1"}]}, first)


@pytest.mark.parametrize("extra_citation", [True, False])
def test_audit_recovers_unique_task_keys_but_checks_the_exact_citations(tmp_path, monkeypatch, extra_citation):
    def audit(entries):
        first, second = entries
        first.update(finding_id="a:one", targets=["a:one"])
        if not extra_citation:
            first["evidence"] = first["evidence"][:1]
        second.update(finding_id="a:two", verdict="insufficient_evidence")
        return [second, first]
    state, drafts, _, out = analyze(tmp_path, monkeypatch, [
        cluster(targets=["a:one", "a:three"]), cluster(targets=["a:two"])], audit=audit)
    assert state["status"] == "completed"
    first, second = state["findings"]
    assert first["audit_task_key"] == "a:one" and second["status"] == "insufficient_evidence"
    assert json.loads((out / "audit-batch-1.json").read_text())["audits"][1]["finding_id"] == "a:one"
    if extra_citation:
        assert not drafts and first["status"] == "insufficient_evidence"
    else:
        assert first["issue"]["finding_id"] == "finding-1"
        assert [d["key"]["targets"] for d in drafts] == [["a:one"]]


def test_audit_never_infers_an_owner_for_a_shared_task_key(tmp_path, monkeypatch):
    def audit(entries):
        first, second = entries
        return [{**first, "finding_id": "a:one"}, second]
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [
        cluster(targets=["a:one", "a:three"]), cluster()], audit=audit)
    assert state["status"] == "blocked" and state["findings"][0]["status"] == "audit_error"
    assert [d["finding"] for d in drafts] == [2]


@pytest.mark.parametrize("problem", ["omitted", "duplicate", "unknown", "malformed", "mixed-id",
                                     "duplicate-task", "two-task-keys", "malformed-task", "foreign-target",
                                     "missing-task", "excluded-task"])
def test_audit_batch_isolates_missing_or_invalid_verdicts(tmp_path, monkeypatch, problem):
    def audit(entries):
        one, two = entries
        task = {**two, "finding_id": "a:two"}
        return {"omitted": [one], "duplicate": [one, two, two],
                "unknown": [one, {**two, "finding_id": "finding-99"}],
                "malformed": [one, {**two, "model_dependent": "true"}],
                "duplicate-task": [one, two, task],
                "two-task-keys": [one, task, {**two, "finding_id": "a:three"}],
                "malformed-task": [one, two, {"finding_id": "a:two", "verdict": "refuted"}],
                "foreign-target": [one, {**task, "targets": ["a:one", "a:two"]}],
                "missing-task": [one, {**task, "targets": []}],
                "excluded-task": [one, {**task, "targets": ["a:three"], "evidence": two["evidence"][:1]}],
                "mixed-id": [one, two, {"finding_id": two["finding_id"], "verdict": "refuted"}]}[problem]
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster(), cluster(targets=["a:two", "a:three"])],
                                  audit=audit)
    assert state["status"] == "blocked"
    assert [d["key"]["targets"] for d in drafts] == [["a:one"]]
    assert state["findings"][1]["status"] == "audit_error"


@pytest.mark.parametrize("swapped", ["targets", "evidence"])
def test_audit_cannot_borrow_other_tasks_or_evidence(tmp_path, monkeypatch, swapped):
    def audit(entries):
        first, second = entries
        return [{**first, swapped: second[swapped]}, second]
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster(), cluster(targets=["a:two"])], audit=audit)
    assert state["findings"][0]["status"] == "insufficient_evidence"
    assert [d["key"]["targets"] for d in drafts] == [["a:two"]]


@pytest.mark.parametrize("configured,expected", [(True, "completed"), (False, "blocked")])
def test_only_selected_target_runs_and_unrelated_daily_drafts_survive(tmp_path, monkeypatch, configured, expected):
    candidates = [cluster(), rerun_cluster("changed_code", "a:three", targets=["a:two", "a:three"])]
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, candidates, configured=configured)
    assert state["status"] == expected
    assert runs == (["a:three"] if configured else [])
    assert any(d["key"]["targets"] == ["a:one"] for d in drafts)
    if configured:
        assert len({f["audit_batch"] for f in state["findings"]}) == 1
        [rerun] = [d for d in drafts if d["finding"] == 2]
        assert "| `a:two` | isolated | 2/2 | not run |" in rerun["body"]
        assert "| `a:three` | isolated | 2/2 | yes |" in rerun["body"]
    else:
        assert len(drafts) == 1 and state["findings"][1]["status"] == "execution_error"


@pytest.mark.parametrize("days,outcome,ready", [(1, "passed", False), (2, "passed", True), (2, "judge_error", False)])
def test_passing_flakiness_probe_needs_independent_repeated_evidence(tmp_path, monkeypatch, days, outcome, ready):
    _, drafts, runs, _ = analyze(tmp_path, monkeypatch, [rerun_cluster("flakiness")],
                                 failing_runs=days, outcome=outcome)
    assert runs == ["a:one"] and bool(drafts) is ready
    if ready:
        assert "rerun passed" in drafts[0]["body"] and "rerun passed" in drafts[0]["observation"]


def test_audit_cannot_drop_the_only_requested_rerun(tmp_path, monkeypatch):
    candidate = rerun_cluster(targets=["a:one", "a:two"])
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [candidate], audit={"targets": ["a:two"]})
    assert not drafts and runs == ["a:one"] and state["findings"][0]["status"] == "insufficient_evidence"


def test_rerun_citation_must_point_to_the_actual_trace(tmp_path, monkeypatch):
    def wrong_trace(entries):
        entry = entries[0]
        entry["evidence"] = [ref.replace("tasks/one/", "tasks/other/") for ref in entry["evidence"]]
        return entries
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [rerun_cluster()], audit=wrong_trace)
    assert not drafts and state["findings"][0]["status"] == "insufficient_evidence"


def test_status_only_cannot_support_a_daily_finding(tmp_path, monkeypatch):
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [cluster()], daily_statuses=["failed", "failed"])
    assert not runs and not drafts and state["findings"][0]["status"] == "insufficient_evidence"


@pytest.mark.parametrize("location,ready", [("src/agent/memory.go:12-15,20-21", True),
                                             ("src/agent/memory.go:15-12", False),
                                             ("src/agent/memory.go:12-15,other.go", False)])
def test_audit_code_ranges_must_reference_one_tracked_file(tmp_path, monkeypatch, location, ready):
    _, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster()], audit={"code_locations": [location]})
    assert bool(drafts) is ready
    if ready:
        assert "memory.go#L12)" in drafts[0]["body"]


@pytest.mark.parametrize("stage", ["followup", "audit"])
def test_review_cancellation_stops_the_run(tmp_path, monkeypatch, stage):
    def cancel(*args):
        raise InterruptedError("Cancelled by workflow")
    with pytest.raises(InterruptedError):
        analyze(tmp_path, monkeypatch, [cluster()], insufficient=[], diagnosis_turns=34,
                extra_tasks=["a:two"] if stage == "followup" else [], **{stage: cancel})
    assert not (tmp_path / "out/issues.json").exists()


@pytest.mark.parametrize("evaluation", [[], ["a:one"]])
def test_fully_reviewed_window_can_have_zero_findings(tmp_path, monkeypatch, evaluation):
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [], evaluation_issues=evaluation)
    assert state["status"] == "completed" and not runs and not drafts
    assert state["diagnosis_coverage"]["reviewed"] == 1


def test_reproduced_and_audited_finding_becomes_one_issue_for_a_coding_agent(tmp_path, monkeypatch):
    state, drafts, runs, out = analyze(tmp_path, monkeypatch, [rerun_cluster()])
    assert state["status"] == "completed" and runs == ["a:one"] and analyze.rejudge == [True]
    assert [f["status"] for f in state["findings"]] == ["issue_ready"]
    [draft] = drafts
    assert draft["action"] == "create" and draft["labels"] == ["auto-improve"]
    assert draft["title"] == "[auto-improve][agent] Saves one-off plans"
    body = draft["body"]
    meta = policy.issue_metadata({"user": {"login": "bot"}, "body": body}, {"bot"})
    assert {k: meta[k] for k in ("domain", "targets")} == {"domain": "agent", "targets": ["a:one"]}
    # The issue carries what a developer needs: command, observed impact, code and acceptance.
    # The reproduce command is the one CI runs, and the revision is where it really ran.
    assert "--suite suites/memory_v1.json \\\n  --task-id one \\\n  --auto-agent-setup" in body
    assert "--agent-url" not in body
    assert "| Task | Environment | Failed daily runs | Reproduced on `main` `0123456789ab` |" in body
    assert "| `a:one` | isolated | 2/2 | yes |" in body
    assert "analyzed on `main` `0123456789ab`" in body and "on `main` `" not in body.split("## Summary")[0]
    observations = json.loads((out / "finding-1/daily-observations.json").read_text())
    assert [o["source"] for o in observations["a:one"]] == ["41-1", "42-1"]
    # Code locations are permalinks at the analyzed commit; the header says where to fix and which model failed.
    assert ("- [`src/agent/memory.go:12`](https://github.com/o/r/blob/0123456789abcdef/src/agent/memory.go#L12)"
            in body and "The task passes 2/3 attempts" in body)
    assert body.split("## Summary")[0].count("**Fix in**: Go code · **Agent model**: `m1` · **Tasks**: 1 (1 reproduced)") == 1
    assert "**Model-dependent**" in body
    # Evidence points at files in the uploaded artifact, not the audit's temporary workspace.
    assert not re.search(r"attempts/[0-9a-f]{20}/", body) and "details/failure" not in body
    assert "finding-1/reproduction-runs/" in body and "daily-run observations of a:one: 2/2 failures" in body
    assert "from 3 daily runs (2026-11-09 to 2026-11-11; 1 ran no tasks)" in body
    assert (out / "issues/01-create.md").is_file()


@pytest.mark.parametrize("change,status", [
    ({"cluster": {"targets": ["z:unobserved"]}}, "invalid"),
    ({"cluster": {"source_paths": ["src/agent/missing.go", "details/failure-001.json"]}}, "invalid"),
    ({"cluster": {"evidence": []}}, "invalid"),
    ({"cluster": {"recheck": {"kind": "changed_code", "target": "a:one", "reason": ""}}}, "invalid"),
    ({"cluster": {"recheck": {"kind": "flakiness", "target": "a:other", "reason": "Check variability"}}}, "invalid"),
    ({"audit": {"evidence": []}}, "insufficient_evidence"),
    ({"cluster": {"judge_review": "disputed"}}, "report_only"),
    ({"cluster": {"fix_target": "unknown"}}, "report_only"),
    ({"cluster": {"fix_target": "benchmark_code"}}, "invalid"),
    ({"evaluation_issues": ["a:one"]}, "invalid"),
    ({"eligible": False}, "invalid"),
    ({"outcome": "passed"}, "not_reproduced"),
    ({"outcome": "judge_error"}, "not_reproduced"),
    ({"audit": {"verdict": "refuted"}}, "refuted"),
    ({"audit": {"verdict": "insufficient_evidence"}}, "insufficient_evidence"),
    ({"audit": {"code_locations": ["src/agent/missing.go:3", "../etc/passwd"]}}, "insufficient_evidence"),
    ({"audit": {"acceptance_criteria": []}}, "insufficient_evidence"),
    ({"audit": {"targets": []}}, "insufficient_evidence"),
    ({"audit": {"targets": ["z:not-in-finding"]}}, "insufficient_evidence"),
])
def test_unsupported_findings_are_never_filed(tmp_path, monkeypatch, change, status):
    options = {k: v for k, v in change.items() if k != "cluster"}
    candidate = rerun_cluster() if "outcome" in change else cluster(**change.get("cluster", {}))
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [candidate], **options)
    assert [f["status"] for f in state["findings"]] == [status] and drafts == []
    assert state["findings"][0].get("reason")


def test_benchmark_findings_reproduce_their_symptom_without_rejudging(tmp_path, monkeypatch):
    symptom = {"kind": "judge_error", "pattern": ""}
    real = policy.reproduction
    assert real("benchmark", {"status": "judge_error", "metrics": {}}, symptom, [])["reproduced"]
    assert not real("benchmark", row(1, False), symptom, [])["reproduced"]
    seen = []
    monkeypatch.setattr(policy, "reproduction", lambda domain, row, s, traces: seen.append((domain, s)) or
                        {"reproduced": True, "symptom_excerpts": ["judge_error"], "reason": "symptom observed"})
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [rerun_cluster(fix_target="benchmark_code", symptom=symptom,
                                                                  source_paths=["benchmark/runner/judge.py"])])
    assert seen == [("benchmark", symptom)] and drafts[0]["title"].startswith("[auto-improve][benchmark]")
    # Rejudging would hide the judge failure the finding is about.
    assert analyze.rejudge == [False]


@pytest.mark.parametrize("target,environment", [("external_code", "isolated"), ("go_code", "adb")])
@pytest.mark.parametrize("failing_runs,status", [(2, "issue_ready"), (1, "not_persistent")])
def test_findings_the_runner_cannot_execute_need_repeated_daily_failures(tmp_path, monkeypatch, failing_runs, status,
                                                                        target, environment):
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [cluster(fix_target=target)],
                                     failing_runs=failing_runs, environment=environment)
    assert runs == [] and [f["status"] for f in state["findings"]] == [status]
    assert len(drafts) == (status == "issue_ready")
    # The day that passed used another model; only the failing model is named.
    assert state["findings"][0]["agent_models"] == ["m1"]


@pytest.mark.parametrize("scope,second_match,accepted", [
    (["a:one"], True, True), (["a:one"], False, False), (["a:two"], True, False),
    (["a:one", "a:two"], True, False),
])
def test_device_benchmark_needs_matching_symptoms_on_audited_targets(scope, second_match, accepted):
    finding = {"key": {"domain": "benchmark"}, "verification": "persistent", "tasks": {"a:one": {"environment": "adb"},
               "a:two": {"environment": "isolated"}},
               "cluster": {"symptom": {"kind": "hard_assertion", "pattern": "forbidden_tools"}}}
    def attempt(source, match):
        return {**observation(source), "hard_assertion_failures": [{"id": "forbidden_tools" if match else "other"}]}
    observed = {"a:one": {"observations": [attempt("41-1", True), attempt("42-1", second_match)]},
                "a:two": {"observations": [attempt("41-1", True), attempt("42-1", True)]}}
    assert driver.audit_scope_supported(finding, scope, observed) is accepted


def test_new_issues_are_ranked_capped_and_deduplicated_within_a_run(tmp_path, monkeypatch):
    clusters = [cluster(title=f"Finding {i}", targets=[f"a:t{i}"]) for i in range(4)]
    clusters.append(cluster(title="Same tasks again", targets=["a:t0", "a:t1"]))
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, clusters, max_issues=2)
    statuses = {f["title"]: f["status"] for f in state["findings"]}
    # With equal daily support, the broadest finding ranks first.
    assert statuses["Same tasks again"] == "issue_ready"
    assert sorted(statuses.values()) == ["duplicate", "duplicate", "issue_ready", "issue_ready", "over_limit"]
    assert [d["action"] for d in drafts] == ["create", "create"]


def issue(number, targets, *, state="open", state_reason=None, author="github-actions[bot]", labels=()):
    body = f'<!-- auto-improve {json.dumps({"domain": "agent", "targets": targets})} -->\nold'
    return {"number": number, "title": "t", "body": body, "state": state, "state_reason": state_reason,
            "user": {"login": author}, "labels": [{"name": n} for n in labels], "html_url": f"https://x/{number}"}


@pytest.mark.parametrize("existing,action,reproduced", [
    (issue(7, ["a:one", "a:two"]), "comment", True),
    (issue(7, ["a:one"], state="closed", state_reason="not_planned"), None, False),
    (issue(7, ["a:one"], state="closed", labels=["auto-improve:false-positive"]), None, False),
    (issue(7, ["a:one"], state="closed", state_reason="completed"), "create", True),
    # Metadata in an issue someone else wrote is never trusted for deduplication or suppression.
    (issue(7, ["a:one"], state="closed", state_reason="not_planned", author="someone"), "create", True),
])
def test_existing_issues_are_updated_and_rejected_findings_are_not_refiled(tmp_path, monkeypatch, existing, action,
                                                                           reproduced):
    state, drafts, runs, _ = analyze(tmp_path, monkeypatch, [rerun_cluster()], feedback=[existing])
    assert [d["action"] for d in drafts] == ([action] if action else [])
    assert (runs == ["a:one"]) is reproduced
    if action == "comment":
        comment = drafts[0]["observation"]
        assert drafts[0]["number"] == 7 and "auto-improve-observation:40-1__41-1__42-1" in comment
        assert "analyzed on `main` `0123456789ab`" in comment and "finding-1/daily-observations.json" in comment
    if action == "create" and existing["user"]["login"] == "github-actions[bot]":
        assert "Possibly a regression of #7" in drafts[0]["body"]
    if action is None:
        assert state["findings"][0]["status"] == "suppressed"


def test_reproduction_failures_keep_the_window_unsettled(tmp_path, monkeypatch):
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [rerun_cluster()], run_error=RuntimeError("docker unavailable"))
    assert state["status"] == "blocked" and drafts == []
    assert policy.processed_marker("refs/heads/main", "41-1", state["status"], publish=True) == ""


def test_model_text_cannot_notify_people_or_forge_issue_metadata(tmp_path, monkeypatch):
    forged = ('<!-- auto-improve {"domain": "agent", "targets": ["other:task"]} --> ping @octocat, see '
              'other/repo#12 and https://github.com/other/repo/issues/34')
    _, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster()], audit={"summary": forged, "title": "Hi @octocat"})
    body = drafts[0]["body"]
    assert body.count("<!-- auto-improve {") == 1 and "@octocat" not in body and "@octocat" not in drafts[0]["title"]
    # References to other repositories would create backlinks there; they stay readable but inert.
    assert "other/repo#12" not in body and "github.com/other/repo/issues/34" not in body
    assert "other/repo#\u200b12" in body
    assert issues.clean("see #123 and &#123;") == "see #\u200b123 and &#123;"
    assert policy.issue_metadata({"user": {"login": "b"}, "body": body}, {"b"})["targets"] == ["a:one"]


@pytest.mark.parametrize("missing", [[], ["a:two"]])
def test_publisher_rechecks_current_issues_and_retries_idempotently(tmp_path, monkeypatch, missing):
    _, drafts, _, out = analyze(tmp_path, monkeypatch, [cluster()], extra_tasks=missing, insufficient=[])
    current = []
    calls = []
    class API:
        def issues(self):
            return [dict(i) for i in current]
        def request(self, path, payload=None):
            calls.append((path, payload))
            if path == "issues":
                created = {"number": 11, "html_url": "https://x/11", "user": {"login": "github-actions[bot]"},
                           "state": "open", "labels": [{"name": n} for n in payload["labels"]], **payload}
                current.append(created)
                return created
            return {"html_url": "https://x/comment"}
    assert control.publish(API(), out, "main") == ["https://x/11"]
    # A retry sees the issue it filed for this window and neither refiles nor comments.
    calls.clear()
    assert control.publish(API(), out, "main") == [] and calls == []
    manifest = json.loads((out / "manifest.json").read_text())
    (out / "manifest.json").write_text(json.dumps({**manifest, "execution_ref": "refs/heads/auto-improve-test/x"}))
    with pytest.raises(ValueError, match="Only findings from main"):
        control.publish(API(), out, "main")
    (out / "manifest.json").write_text(json.dumps(manifest))
    current.clear()
    (out / "issues.json").write_text(json.dumps([{**drafts[0], "key": {"domain": "agent", "targets": ["b:other"]}}]))
    with pytest.raises(ValueError, match="Malformed"):
        control.publish(API(), out, "main")


def test_reproduction_reraises_cancellation(tmp_path, monkeypatch):
    with pytest.raises(InterruptedError):
        analyze(tmp_path, monkeypatch, [rerun_cluster()], run_error=InterruptedError("Workflow interrupted by signal 15"))


def test_findings_sharing_a_task_are_classified_against_their_own_symptom(tmp_path, monkeypatch):
    shared = dict(fix_target="benchmark_code", source_paths=["benchmark/runner/judge.py"])
    clusters = [rerun_cluster(title="Judge fails", symptom={"kind": "judge_error", "pattern": ""}, **shared),
                rerun_cluster(title="Setup fails", symptom={"kind": "setup_failure", "pattern": "boot"}, **shared)]
    state, _, runs, _ = analyze(tmp_path, monkeypatch, clusters, outcome="judge_error")
    assert runs == ["a:one"]
    reproduced = {f["title"]: f["reproduction"]["a:one"]["reproduced"] for f in state["findings"]}
    assert reproduced == {"Judge fails": True, "Setup fails": False}


def test_dashboard_only_sources_do_not_block_a_failure_free_window(tmp_path):
    run = tmp_path / "benchmark/runs/ci-42-1-case"
    run.mkdir(parents=True)
    (run / "manifest.json").write_text("{}")
    (run / "results.jsonl").write_text(json.dumps({"task_id": "t", "status": "passed"}) + "\n")
    sources = [("41", "1"), ("42", "1")]
    assert evidence.source_failures_window(tmp_path, sources, {}, empty=frozenset({"41-1"})) == ([], [])
    _, warnings = evidence.source_failures_window(tmp_path, sources, {})
    assert warnings == ["No completed suite manifests for source run 41-1"]
    # A window in which every source ran no task is settled too.
    assert evidence.source_failures_window(tmp_path, [("41", "1")], {}, empty=frozenset({"41-1"})) == ([], [])


def test_audit_narrows_an_issue_to_one_root_cause(tmp_path, monkeypatch):
    mixed = cluster(title="Saves plans and secrets", targets=["a:one", "a:secret"])
    state, drafts, _, out = analyze(tmp_path, monkeypatch, [mixed], audit={"targets": ["a:secret"]})
    [finding], [draft] = state["findings"], drafts
    # The issue, its dedup identity and its evidence cover only the audited root cause.
    assert finding["key"]["targets"] == ["a:secret"] and finding["diagnosed_targets"] == ["a:one", "a:secret"]
    meta = policy.issue_metadata({"user": {"login": "b"}, "body": draft["body"]}, {"b"})
    assert meta["targets"] == ["a:secret"] and "`a:one`" not in draft["body"]
    assert list(json.loads((out / "finding-1/daily-observations.json").read_text())) == ["a:secret"]


def test_narrowing_onto_rejected_tasks_is_suppressed(tmp_path, monkeypatch):
    rejected = issue(9, ["a:secret"], state="closed", state_reason="not_planned")
    mixed = cluster(title="Saves plans and secrets", targets=["a:one", "a:secret"])
    state, drafts, _, _ = analyze(tmp_path, monkeypatch, [mixed], audit={"targets": ["a:secret"]}, feedback=[rejected])
    assert drafts == [] and state["findings"][0]["status"] == "suppressed"


@pytest.mark.parametrize("task,flags,bridge", [
    ({"suite": "suites/s.json", "environment": "isolated"}, [], False),
    ({"suite": "suites/s.json", "environment": "mobilegym", "execution_mode": "realtime-text",
      "target_platform": "android"}, ["--execution-mode realtime-text", "--target-platform android"], True),
])
def test_reproduce_command_matches_the_ci_invocation(task, flags, bridge):
    command = issues.reproduce_command(task, "case:t")
    assert "--auto-agent-setup" in command and "--agent-url" not in command
    assert all(flag in command for flag in flags)
    assert ("--environment-url" in command) is bridge


@pytest.mark.parametrize("pattern", ["^(a+)+$", "^a*a*a*a*a*a*a*a*b$", "(x)\\1"])
def test_symptom_patterns_are_literal_and_match_in_linear_time(pattern):
    # Regex syntax is plain text: adversarial patterns neither backtrack nor match by accident.
    row = {"metrics": {"error": "a" * (policy.SYMPTOM_TEXT_LIMIT - 1) + "!"}}
    started = time.monotonic()
    assert policy.symptom_matches({"kind": "error_text", "pattern": pattern}, row, []) == []
    assert time.monotonic() - started < 0.5
    symptom = {"kind": "error_text", "pattern": "Socket Missing | connection closed"}
    policy.validate_symptom(symptom)
    assert policy.symptom_matches(symptom, {"metrics": {"error": "dial: socket missing"}}, [])
    assert policy.symptom_matches(symptom, {"metrics": {"error": "Connection closed by peer"}}, [])
    with pytest.raises(policy.InvalidFinding):
        policy.validate_symptom({"kind": "error_text", "pattern": " | "})


def test_symptom_search_is_bounded_to_a_prefix_of_each_text():
    row = {"metrics": {"error": "x" * policy.SYMPTOM_TEXT_LIMIT + "late marker"}}
    assert policy.symptom_matches({"kind": "error_text", "pattern": "late marker"}, row, []) == []
    row = {"metrics": {"error": "early marker" + "x" * 10000}}
    assert policy.symptom_matches({"kind": "error_text", "pattern": "early marker"}, row, [])


def test_footer_claims_a_fresh_reproduction_only_when_one_ran(tmp_path, monkeypatch):
    _, drafts, _, _ = analyze(tmp_path, monkeypatch, [cluster(fix_target="external_code")])
    assert "were not reproduced" in drafts[0]["body"] and "the fresh reproduction" not in drafts[0]["body"]


def test_cancellation_survives_unreadable_evidence(tmp_path, monkeypatch):
    from ci.plan import Catalog, SuiteCase
    root = tmp_path / "root"
    monkeypatch.setattr(execution, "load_catalog", lambda **_: Catalog((SuiteCase("case", "suite.json", "isolated"),)))
    def fake_command(args, **kwargs):
        run = root / "benchmark/runs" / args[4]
        run.mkdir(parents=True)
        (run / "manifest.json").write_text("{partial")
        raise InterruptedError("Workflow interrupted by signal 15")
    monkeypatch.setattr(execution, "command", fake_command)
    out = tmp_path / "out"
    with pytest.raises(InterruptedError):
        execution.run_task(root, "case:t", 1, "image", out, deadline=time.monotonic() + 3600)
    assert "JSONDecodeError" in (out / "evidence-error.log").read_text()


def test_stale_work_directories_are_swept_without_touching_the_current_run(tmp_path):
    for name in ("auto-improve-1-1", "auto-improve-2-1", "auto-improve-3-1", "auto-improve-x", "other"):
        (tmp_path / name / "source").mkdir(parents=True)
    assert execution.cleanup_stale_work(tmp_path, "auto-improve-3-1") == ["auto-improve-1-1", "auto-improve-2-1"]
    assert sorted(p.name for p in tmp_path.iterdir()) == ["auto-improve-3-1", "auto-improve-x", "other"]


def test_prepare_uses_selected_revision_and_refuses_legacy_phones(tmp_path, monkeypatch):
    calls = []
    monkeypatch.setattr(execution, "command", lambda args, **kw: calls.append(args))
    benchmark = tmp_path / "benchmark"
    parser = benchmark / "ci/prepare_images.py"
    parser.parent.mkdir(parents=True)
    parser.write_text('parser.add_argument("--mobilegym-log", required=True)')
    out = tmp_path / "build"
    with pytest.raises(ValueError, match="pre-migration"):
        execution.prepare(tmp_path, "image", {"mobilegym"}, out, 30)
    assert not calls
    execution.prepare(tmp_path, "image", {"isolated"}, out, 30)
    assert calls[-1][calls[-1].index("--mobilegym-log") + 1] == str((out / "mobilegym.log").resolve())
    parser.write_text("")
    bridge = benchmark / "mobilegym/bridge/remote.py"
    bridge.parent.mkdir(parents=True)
    bridge.touch()
    execution.prepare(tmp_path, "image", {"mobilegym"}, out, 30)
    assert "--mobilegym-log" not in calls[-1]
