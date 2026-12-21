import json
from pathlib import Path

import pytest

from ci.gate_verdict import TEXT_TOOL_CALL, judge, retry_matrix
from ci.plan import SuiteCase

CASE = SuiteCase(id="local", suite="suites/s.json", environment="isolated",
                 task_ids=["stable", "flaky", "broken", "unscored", "text_call", "setup_env"])


def _write(runs_dir: Path, prefix: str, statuses: dict[str, str]) -> None:
    run_dir = runs_dir / f"{prefix}-local"
    run_dir.mkdir(parents=True)
    rows = []
    for task_id, status in statuses.items():
        reply = "<parcel_call><default_api:touch_gesture/></parcel_call>" if task_id == "text_call" else "done"
        task_dir = run_dir / "tasks" / task_id
        task_dir.mkdir(parents=True)
        (task_dir / "trace.json").write_text(
            json.dumps({"tool_calls": [], "final_response": reply}), encoding="utf-8"
        )
        rows.append({"task_id": task_id, "status": status,
                     "artifact_dir": f"/runner/benchmark/runs/{run_dir.name}/tasks/{task_id}",
                     # The runner marks an unscored setup failure as ineligible.
                     "metrics": {"agent_eligible": task_id != "setup_env"}})
    (run_dir / "results.jsonl").write_text(
        "".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8"
    )


def test_gate_passes_a_task_once_any_pass_succeeds_and_retries_only_the_rest(
    tmp_path: Path,
) -> None:
    _write(tmp_path, "first", {"stable": "passed", "flaky": "failed",
                               "broken": "failed", "unscored": "judge_error",
                               "text_call": "failed", "setup_env": "failed"})
    first = judge((CASE,), runs_dir=tmp_path, run_id_prefixes=["first"])
    assert retry_matrix((CASE,), first)["include"][0]["task_ids"] == [
        "flaky", "broken", "unscored", "text_call", "setup_env",
    ]

    # The retry omits "unscored" entirely, as when its case fails to start.
    _write(tmp_path, "retry", {"flaky": "passed", "broken": "failed", "text_call": "failed",
                               "setup_env": "failed"})
    final = {v.task_id: v for v in judge((CASE,), runs_dir=tmp_path,
                                         run_id_prefixes=["first", "retry"])}

    assert final["stable"].statuses == ("passed",)
    assert final["flaky"].passed and final["flaky"].flaky
    assert not final["broken"].passed and final["broken"].kind == "regression"
    assert final["unscored"].statuses == ("judge_error", "missing")
    assert final["unscored"].kind == "unverified"
    assert final["broken"].blocking and final["unscored"].blocking
    assert final["text_call"].statuses == ("model_format", "model_format")
    assert final["text_call"].kind == "model_format" and not final["text_call"].blocking
    assert final["setup_env"].statuses == ("environment", "environment")
    assert final["setup_env"].kind == "unverified" and final["setup_env"].blocking


@pytest.mark.parametrize(("reply", "text_call"), [
    ("<parcel_call><default_api:touch_gesture><point/></default_api:touch_gesture></parcel_call>", True),
    ("<call_default_api:recall_memory{tags:[games]}/>", True),
    ("<recall_memory><tags>[writing]</tags></recall_memory>", True),
    ("recall_memory(tags=[writing,feedback], types=[preference])", True),
    ("<final_answer>B</final_answer>", False),
    ("<final_answer>Use the example `get_weather()`.</final_answer>", False),
    ("Use the example `get_weather()`.", False),
    ("Your preferred city is Hangzhou.", False),
])
def test_text_tool_call_forms(reply: str, text_call: bool) -> None:
    assert bool(TEXT_TOOL_CALL.fullmatch(reply)) is text_call


@pytest.mark.parametrize("first_status", ["mobilegym_version_mixed", "missing"])
def test_absent_task_in_mixed_pass_is_not_flaky_on_retry(tmp_path, first_status):
    _write(tmp_path, "first", {"stable": "passed", "broken": "failed"})
    if first_status == "mobilegym_version_mixed":
        (tmp_path / "first-local" / "manifest.json").write_text(
            json.dumps({"mobilegym_commit": "abc, def"}), encoding="utf-8",
        )
    _write(tmp_path, "retry", {"unscored": "passed"})
    verdicts = judge((CASE,), runs_dir=tmp_path, run_id_prefixes=["first", "retry"])
    task = next(v for v in verdicts if v.task_id == "unscored")
    assert task.statuses == (first_status, "passed")
    assert task.flaky == (first_status == "missing")
