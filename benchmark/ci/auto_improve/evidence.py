"""Load benchmark results for diagnosis without turning missing evidence into success."""
from __future__ import annotations

import json
import os
from pathlib import Path
from typing import Any

from ci.plan import load_catalog
from runner.analysis import AnalysisConfig, redact_text
from runner.metrics import status_fields

# Keep individual values readable in one tool response. Oversized fields
# remain intact in the per-task file, with a pointer in the index.
INDEX_FIELD_CHARS = 1600


def sanitize(value: Any) -> Any:
    if isinstance(value, dict):
        secret_fields = {"api_key", "token", "password", "secret", "authorization", "control_token"}
        return {k: "[REDACTED]" if str(k).lower() in secret_fields else sanitize(v) for k, v in value.items()}
    if isinstance(value, list):
        return [sanitize(v) for v in value]
    if isinstance(value, str):
        text = redact_text(value, AnalysisConfig())
        for name, secret in os.environ.items():
            if any(part in name.upper() for part in ("KEY", "TOKEN", "SECRET", "PASSWORD")) and len(secret) >= 8:
                text = text.replace(secret, "[REDACTED]")
        return text
    return value


def read_json(path: Path) -> Any:
    return json.loads(path.read_text(encoding="utf-8"))


def results(path: Path) -> list[dict]:
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]


def catalog_tasks(root: Path) -> dict[str, dict]:
    catalog = load_catalog(catalog_path=root / "benchmark/ci/suites.json",
                           suites_dir=root / "benchmark/suites")
    tasks = {}
    for case in catalog.cases:
        suite = read_json(root / "benchmark" / case.suite)
        for task in suite["tasks"]:
            if case.task_ids and task["id"] not in case.task_ids:
                continue
            if task.get("platforms") and case.target_platform != "auto" and case.target_platform not in task["platforms"]:
                continue
            tasks[f"{case.id}:{task['id']}"] = {"task": task, "case_id": case.id,
                                                  "environment": case.environment, "suite": case.suite,
                                                  "runnable": case.runnable, "execution_mode": case.execution_mode,
                                                  "target_platform": case.target_platform}
    return tasks


def source_failures_window(artifact: Path, sources: list[tuple[str, str]],
                           tasks: dict[str, dict], *, empty: frozenset[str] = frozenset(),
                           excluded_judge_errors: dict[str, int] | None = None) -> tuple[list[dict], list[str]]:
    """Group observations by task, excluding only attempts the benchmark could not judge."""
    prefixes = {f"ci-{source_id}-{attempt}-": f"{source_id}-{attempt}" for source_id, attempt in sources}
    grouped: dict[str, list[dict]] = {}
    warnings = []
    runs = artifact / "benchmark/runs"
    if not runs.is_dir():
        raise ValueError("Benchmark artifact has no run directories")
    manifests: set[str] = set()
    for run_dir in sorted(runs.iterdir()):
        prefix = next((p for p in prefixes if run_dir.name.startswith(p)), None)
        if prefix is None or not (run_dir / "manifest.json").is_file():
            continue
        source_identity = prefixes[prefix]
        manifests.add(source_identity)
        manifest = read_json(run_dir / "manifest.json")
        case_id = run_dir.name[len(prefix):]
        suite_file = run_dir / "suite.json"
        source_tasks = {t["id"]: t for t in read_json(suite_file).get("tasks", [])} if suite_file.is_file() else {}
        try:
            rows = results(run_dir / "results.jsonl")
        except (OSError, ValueError) as exc:
            warnings.append(f"{run_dir.name}: results unavailable: {exc}")
            continue
        for row in rows:
            if str(row.get("status", "")).strip().lower() == "judge_error":
                if excluded_judge_errors is not None:
                    excluded_judge_errors[source_identity] = excluded_judge_errors.get(source_identity, 0) + 1
                continue
            task_id = row.get("task_id")
            if (not isinstance(task_id, str) or not task_id or Path(task_id).name != task_id
                    or task_id in {".", ".."} or "\\" in task_id):
                warnings.append(f"{run_dir.name}: invalid task identity")
                continue
            try:
                repeat = int(row.get("attempt", 1))
                if repeat < 1:
                    raise ValueError()
            except (ValueError, TypeError):
                warnings.append(f"{run_dir.name}:{task_id}: invalid attempt identity")
                continue
            key = f"{case_id}:{task_id}"
            _, failure_class, eligible = status_fields(row)
            item = {"key": key, "source": source_identity, "status": row.get("status"),
                    "failure_class": failure_class, "agent_eligible": eligible, "repeat": repeat,
                    "metrics": row.get("metrics"), "rubric": row.get("rubric"),
                    "hard_assertion_failures": row.get("hard_assertion_failures"),
                    "task_prompt": row.get("task_prompt"), "final_response": row.get("final_response"),
                    "task": source_tasks.get(task_id),
                    "current_task": tasks.get(key, {}).get("task"),
                    "manifest": {k: manifest.get(k) for k in ("git_sha", "agent_model", "judge_config",
                                  "suite_sha256", "target_platform", "execution_environment")}}
            local_dir = run_dir / "tasks" / task_id
            if repeat > 1 or (local_dir / "attempt_1").is_dir():
                local_dir /= f"attempt_{repeat}"
            for name in ("judge.json", "trace.json", "history.json", "environment_state.json"):
                path = local_dir / name
                if path.is_file():
                    try:
                        item[name.removesuffix(".json")] = read_json(path)
                    except ValueError:
                        warnings.append(f"{key}: invalid {name}")
            for name in ("pre.jpg", "post.jpg"):
                path = local_dir / name
                if path.is_file():
                    item[name.removesuffix(".jpg") + "_image"] = str(path)
            grouped.setdefault(key, []).append(sanitize(item))
    failures = []
    for key, observations in sorted(grouped.items()):
        failed = [o for o in observations if status_fields(o)[0] is not True]
        if not failed:
            continue
        failures.append({"key": key, "failure_count": len({o["source"] for o in failed}),
                         "run_count": len({o["source"] for o in observations}), "observations": observations})
    # A dashboard-only source ran no task: that is known, not missing evidence.
    missing = sorted(set(prefixes.values()) - manifests - empty)
    warnings.extend(f"No completed suite manifests for source run {identity}" for identity in missing)
    if not manifests and set(prefixes.values()) - empty:
        warnings.append("No completed suite manifests in source window")
    return failures, warnings


def _tool_label(call: dict) -> str:
    """Show the operation and exceptional flags, keeping arguments and results in the trace."""
    flags = []
    if call.get("is_error"):
        flags.append("error")
    if call.get("has_result") is False:
        flags.append("no result")
    if call.get("not_dispatched"):
        flags.append("not dispatched")
    return str(call.get("tool") or "?") + (f" [{', '.join(flags)}]" if flags else "")


def _tool_sequence(calls: list[dict]) -> list[str]:
    sequence = []
    for call in calls:
        label = _tool_label(call)
        nested = call.get("device_cli_calls")
        if isinstance(nested, list) and nested:
            label += " (" + ", ".join(_tool_label(c) for c in nested if isinstance(c, dict)) + ")"
        sequence.append(f"{call.get('step', '?')}: {label}")
    return sequence


def index_observation(record: dict) -> dict:
    """Expose recorded outcomes without copying tool inputs, results or conversation history."""
    entry = {k: record[k] for k in ("source", "repeat", "status", "failure_class", "agent_eligible") if k in record}
    if status_fields(record)[0] is True:
        return entry
    metrics = record["metrics"] if isinstance(record.get("metrics"), dict) else {}
    judge = record["judge"] if isinstance(record.get("judge"), dict) else {}
    trace = record["trace"] if isinstance(record.get("trace"), dict) else {}
    fields = {
        "task_prompt": record.get("task_prompt") or (record.get("task") or {}).get("prompt"),
        "hard_assertion_failures": record.get("hard_assertion_failures"),
        "rubric": record.get("rubric") or judge.get("verdicts"),
        "judge_notes": judge.get("overall_notes"),
        "error": metrics.get("error"),
        "first_failure_stage": metrics.get("first_failure_stage"),
        "final_response": (record["final_response"] if record.get("final_response") is not None
                           else trace.get("final_response")),
    }
    calls = trace.get("tool_calls")
    if isinstance(calls, list) and all(isinstance(call, dict) for call in calls):
        fields["tool_sequence"] = _tool_sequence(calls)
    for key, value in fields.items():
        if value is None or (value == [] and key != "tool_sequence"):
            continue
        if len(json.dumps(value, ensure_ascii=False)) > INDEX_FIELD_CHARS:
            entry.setdefault("detail_only", []).append(key)
        else:
            entry[key] = value
    return entry


def source_identity(source_id: str, attempt: str) -> str:
    if not source_id.isdigit() or not attempt.isdigit():
        raise ValueError("Source run ID and attempt must be numeric")
    return f"{source_id}-{attempt}"
