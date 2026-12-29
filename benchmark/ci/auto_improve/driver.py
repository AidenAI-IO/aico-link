"""Daily evidence -> diagnosis -> optional targeted reruns -> independent audit -> issue drafts.

Nothing here edits code or publishes. The separate publisher files the drafts in
issues.json after rechecking them against the repository's current issues.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import time

from ci.auto_improve import evidence, execution, issues, policy, review
from ci.plan import HARDWARE_ENVIRONMENTS
from runner.metrics import status_fields

# Finding states that produce an issue action in issues.json.
PUBLISHABLE = {"issue_ready", "update_ready"}
REVIEW_SECONDS = 900
MIN_REVIEW_SECONDS = 30
# Bound the number of full issue bodies a reviewer must return in one structured response.
AUDIT_BATCH_SIZE = 8


def progress(stage: str) -> None:
    print(f"[auto-improve] {stage}", flush=True)


def write(path: Path, value, *, indent: int = 2) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temp = path.with_suffix(".tmp")
    temp.write_text(json.dumps(evidence.sanitize(value), indent=indent, ensure_ascii=False) + "\n")
    temp.replace(path)


def git(root: Path, *args: str) -> str:
    return subprocess.check_output(["git", *args], cwd=root, text=True,
                                   env={**os.environ, "GIT_EDITOR": "true", "GIT_TERMINAL_PROMPT": "0"}, timeout=120).strip()


def tracked_files(repo: Path) -> set[str]:
    return set(subprocess.check_output(["git", "ls-files", "-z"], cwd=repo, timeout=120).decode().split("\0")) - {""}


def trusted_authors() -> set[str]:
    """Accounts whose issue metadata the pipeline trusts: the workflow token's bot and an optional bot user."""
    extra = os.environ.get("AUTO_IMPROVE_ISSUE_AUTHOR", "")
    return {"github-actions[bot]", *(name.strip() for name in extra.split(",") if name.strip())}


def detail_file(number: int) -> str:
    return f"details/failure-{number:03d}.json"


def workspace(out: Path, name: str, repo: Path, payload: dict, *, include_code: bool = True,
              image_root: Path | None = None) -> Path:
    path = out / name
    path.mkdir(parents=True, exist_ok=False)
    if include_code:
        review.stage_code(repo, path, scopes=("agent", "benchmark", "external"))
    # Evidence images must be accessible within restricted file-tool roots.
    def materialize(value):
        if isinstance(value, dict):
            result = {}
            for key, item in value.items():
                if (key in {"pre_image", "post_image"} and isinstance(item, str) and image_root
                        and Path(item).resolve().is_relative_to(image_root.resolve()) and Path(item).is_file()):
                    source = Path(item)
                    target = path / "images" / (policy.digest(item)[:20] + source.suffix)
                    target.parent.mkdir(exist_ok=True)
                    shutil.copyfile(source, target)
                    result[key] = str(target.relative_to(path))
                elif (key == "evidence" and isinstance(item, str) and Path(item).is_dir()
                      and Path(item).resolve().is_relative_to(out.resolve())
                      and Path(item).name == "evidence" and Path(item).parent.name == "1"
                      and Path(item).parents[2].name == "reproduction-runs"):
                    target = path / "attempts" / policy.digest(item)[:20]
                    shutil.copytree(item, target, dirs_exist_ok=True)
                    result[key] = str(target.relative_to(path))
                else:
                    result[key] = materialize(item)
            return result
        if isinstance(value, list):
            return [materialize(item) for item in value]
        return value
    staged = materialize(payload)
    attempts = path / "attempts"
    if attempts.is_dir():
        # Reviewers otherwise see only top-level files and miss per-task traces.
        write(path / "evidence-index.json", {
            str(attempt.relative_to(path)): sorted(str(f.relative_to(path)) for f in attempt.rglob("*") if f.is_file())
            for attempt in sorted(attempts.iterdir()) if attempt.is_dir()})
    if "failures" in staged:
        # Full observations are large; index them and keep each in an addressable file.
        details = path / "details"
        details.mkdir()
        indexed = []
        for number, failure in enumerate(staged["failures"], 1):
            write(path / detail_file(number), failure)
            summary = {k: failure[k] for k in ("key", "failure_count", "run_count", "agent_eligible", "can_rerun")
                       if k in failure}
            summary["observations"] = [evidence.index_observation(o) for o in failure["observations"]]
            summary["detail_file"] = detail_file(number)
            indexed.append(summary)
        staged["failures"] = indexed
        history = staged.get("history")
        if history is not None:
            history_file = "details/history.json"
            write(path / history_file, history)
            staged["history"] = {"detail_file": history_file}
    write(path / "input.json", staged, indent=0)
    return path


def ask(out: Path, name: str, repo: Path, payload: dict, prompt: str, schema: dict, deadline: float,
        *, image_root: Path | None = None, max_turns: int | None = None) -> dict:
    if deadline - time.monotonic() < MIN_REVIEW_SECONDS:
        raise TimeoutError("Budget exhausted before review")
    progress(f"review start: {name}")
    stage = workspace(out, name, repo, payload, image_root=image_root)
    try:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("Budget exhausted staging review")
        result = review.ask(stage, prompt, schema, timeout=min(REVIEW_SECONDS, remaining), max_turns=max_turns)
        write(out / f"{name}.json", result)
        progress(f"review completed: {name}")
        return result
    finally:
        error_log = stage / "session-error.log"
        if error_log.is_file():
            (out / f"{name}-error.log").write_text(evidence.sanitize(error_log.read_text(errors="replace")))
        usage = stage / "session-usage.json"
        if usage.is_file():
            write(out / f"{name}-usage.json", evidence.read_json(usage))
        else:
            write(out / f"{name}-usage.json", {"total_cost_usd": None, "subtype": "usage_unavailable"})
        shutil.rmtree(stage)


def compact_issues(feedback: list[dict], trusted: set[str]) -> list[dict]:
    """Earlier findings and their outcome, so diagnosis does not re-propose rejected ones."""
    rows = []
    for issue in feedback:
        meta = policy.issue_metadata(issue, trusted)
        if meta is None:
            continue
        rows.append({"number": issue.get("number"), "title": issue.get("title"), "state": issue.get("state"),
                     "state_reason": issue.get("state_reason"), "domain": meta["domain"], "targets": meta["targets"],
                     "labels": [label.get("name") if isinstance(label, dict) else label for label in issue.get("labels") or []]})
    return rows


DIAGNOSIS_PROMPT = (
    "Read the entire input.json index first, paging if needed. Compare outcomes across days and group similar "
    "symptoms before opening files. Benchmark judge_error attempts have been excluded. Start with the failed "
    "assertions, rubric verdicts, actual answers and ordered tool calls in observations. A field in detail_only "
    "is available in detail_file. For promising groups and ambiguous cases, inspect the relevant original "
    "traces, judge evidence and screenshots there. Check source-files.json for exact paths as needed. "
    "Compare failed and successful attempts. Find the first deviation from expected behavior in the trace, "
    "separating timeouts, environment failures and grading defects from agent behavior. Verify the cause against "
    "current code, task definitions and successful neighboring cases. Account for every task. "
    "Use clusters only for evidence-backed findings with valid source paths. "
    "Default to recheck.kind=none with empty target and reason when daily evidence and source suffice. "
    "Only request a rerun when it can resolve a specific doubt about a supported hypothesis: incomplete_trace, "
    "changed_code (the relevant implementation or task changed), flakiness, or competing_causes. "
    "For a rerun, copy ONE representative runnable target from that cluster and explain in reason which "
    "observable result would resolve the doubt. Only tasks with can_rerun=true can be selected. "
    "Never request a rerun just because the commit differs or for external_code. If there is no concrete "
    "hypothesis or a necessary check cannot run, record insufficient_evidence. "
    "For grading or setup problems include the exact detail_file as an entry in evaluation_issues.evidence. "
    "For other examined tasks use insufficient_evidence with the exact task key, its detail_file and a "
    "concrete reason tied to the evidence. "
    "Omit tasks you did not examine, including when out of turns. Never classify them as insufficient_evidence. "
    "Cluster supported common root causes and copy each target verbatim from a failure's `key` in input.json; "
    "never invent or abbreviate one. Each cluster "
    "becomes at most one issue for a developer, so only group failures that share one root cause. "
    "Inspect original task evidence and source before claiming a root cause. source_paths must contain "
    "existing repository source files, never details/trace/history files. "
    "Inspect supplied images for visual claims; absent images or unresolved "
    "coordinate/fixture alternatives mean insufficient_evidence. Attribute grading or setup problems to the "
    "benchmark (benchmark_code/task_definition) and list those tasks in evaluation_issues; they are never agent "
    "defects. For a benchmark finding, name an observable symptom: setup_failure, "
    "environment_failure, tool_error (matching failed tool result text), hard_assertion (matching id/actual), "
    "or error_text (matching metrics error), with a short literal pattern: text matched case-insensitively, "
    "with | separating alternatives (no regular expressions). For agent or external_code "
    "use symptom kind=none, pattern=''. Hardware, firmware, app or service code that this benchmark cannot "
    "execute is external_code. existing_issues lists earlier findings and how people resolved them: do not "
    "propose a finding a person closed as not planned or false positive unless new evidence contradicts that "
    "outcome. If an OPEN issue already tracks a cause that still fails in this window, still propose it as a "
    "cluster with exactly that issue's targets (those still failing): the pipeline audits it and adds a "
    "follow-up to the issue instead of filing a duplicate. Never propose new targets for an open issue's cause "
    "in the same cluster; a different cause is its own cluster. Each failure detail contains observations from all selected daily runs; prefer persistent causes "
    "and mark a cluster supported only when evidence supports its cause. Do not propose code edits.")

AUDIT_PROMPT = (
    "Read input.json and source-files.json. Independently audit each finding in findings. Return one audits "
    "entry per examined finding. Copy its finding_id exactly from the schema's allowed IDs. Never use a task "
    "key as finding_id. Never transfer evidence or targets across "
    "findings. Omit unexamined findings. Group independent file reads and keep each verdict concise. "
    "Try to refute each hypothesis against current code and actual behavior. Use failures to look up each "
    "target by key, open its detail_file and inspect the original recorded traces, assertions and relevant images. "
    "For EACH confirmed target include its exact detail_file in evidence, plus concrete observations. "
    "Omit detail_file citations for any targets you exclude from the verdict. "
    "For daily verification establish the cause from the daily evidence and current source. For persistent "
    "verification require the same cause in at least two distinct daily runs. Neither had a fresh attempt. "
    "For rerun verification, read the representative target's fresh trace under reproduction[target].evidence "
    "(evidence-index.json lists the files), cite its exact attempts/.../trace.json path in evidence "
    "(or attempts/.../results.jsonl if no trace was recorded) and explain whether it resolves "
    "the recheck question. An unrelated failure does not confirm the hypothesis. Never imply other targets "
    "were rerun. A single pass does not establish a fix. For a suspected intermittent issue a pass can coexist "
    "with repeated, independently verified historical failures. Explain any contrary evidence. "
    "A verdict that cites only summaries is incomplete. Check, citing evidence: does the failure occur for the stated "
    "reason; is it an agent, benchmark or external defect as claimed, or actually evaluator scoping, setup, "
    "environment or model flakiness; do the cited code locations really implement the failing behavior? "
    "Return verdict=confirmed only if the evidence establishes both the failure and its cause; refuted if the "
    "evidence contradicts the finding; otherwise insufficient_evidence. One issue must describe one root cause "
    "with one fix: in targets, list only the confirmed targets that share it (including the selected target "
    "if a rerun was required), and "
    "leave out targets whose cause or fix differs, even if the diagnosis grouped them; they can be reported "
    "separately. Write the issue about those targets only. For a confirmed finding, write the issue "
    "for a developer who will fix it locally with a coding agent: a specific title (no prefix), a summary, "
    "the user-visible impact, reproduction notes beyond the standard command (setup, environment, what to "
    "look for), expected and actual behavior, the root cause, fix_layer (where the fix belongs), model_dependent "
    "(true when the code or prompt already states the right behavior and the agent model does not follow it, so "
    "a stronger model may pass; say in root_cause what a fix can still guard), code_locations as repository paths with optional "
    ":line, evidence as short citations of trace/judge/screenshot files, and acceptance_criteria that a fix must "
    "meet (for example the target tasks passing at least 2 of 3 attempts). In the issue, keep what was observed "
    "(expected, actual, evidence) separate from the root-cause analysis and from fix_direction. fix_direction is "
    "an optional, non-binding hint: before proposing one, check it against legitimate uses of the same code, "
    "including the neighboring tasks that must keep passing, and leave it empty if it could block valid behavior "
    "or you are unsure. Do not quote secrets.")


def write_observations(out: Path, finding: dict, failures: list[dict]) -> None:
    """Retain each daily run's outcome for the finding's tasks, so an issue's history is checkable."""
    by_key = {f["key"]: f for f in failures}
    rows = {target: [{"source": o.get("source"), "status": o.get("status"), "repeat": o.get("repeat"),
                      "failure_class": o.get("failure_class"), "agent_eligible": o.get("agent_eligible"),
                      "hard_assertion_failures": o.get("hard_assertion_failures"),
                      "error": (o.get("metrics") or {}).get("error"),
                      "git_sha": (o.get("manifest") or {}).get("git_sha"),
                      "agent_model": (o.get("manifest") or {}).get("agent_model")}
                     for o in by_key.get(target, {}).get("observations", [])]
            for target in finding["key"]["targets"]}
    write(out / f"finding-{finding['number']}" / "daily-observations.json", rows)
    # Only models that failed: a day that passed with another model does not implicate it.
    finding["agent_models"] = sorted({(o.get("manifest") or {}).get("agent_model") for t in finding["key"]["targets"]
                                      for o in by_key.get(t, {}).get("observations", [])
                                      if status_fields(o)[0] is not True} - {None, ""})


def rescope(finding: dict, targets: list[str], failures: list[dict], feedback: list[dict],
            trusted: set[str], out: Path) -> None:
    """Narrow a finding to the audit's one-root-cause targets and recompute its identity and dedup plan."""
    if targets == finding["key"]["targets"]:
        return
    finding["diagnosed_targets"] = finding["key"]["targets"]
    key = policy.finding_key(finding["key"]["domain"], targets)
    finding.update({"key": key, "signature": policy.digest(key)[:24],
                    "failing_runs": policy.failing_runs(failures, targets),
                    "failures_by_target": {t: finding["failures_by_target"][t] for t in targets},
                    "runs_by_target": {t: finding["runs_by_target"][t] for t in targets},
                    "tasks": {t: finding["tasks"][t] for t in targets if t in finding["tasks"]},
                    "reproduction": {t: r for t, r in finding.get("reproduction", {}).items() if t in targets},
                    "reproduced_targets": [t for t in finding.get("reproduced_targets", []) if t in targets],
                    "plan": policy.plan_issue(key, feedback, trusted)})
    write_observations(out, finding, failures)


def audit_attempt(record: dict) -> dict:
    """One fresh attempt as the auditor sees it: classification, result, and its trace directory.

    `evidence` is the attempt's directory and is staged as attempts/<digest>; the other
    fields summarize the result so the auditor knows what to look for in it.
    """
    row = record.get("row") or {}
    result = {key: row.get(key) for key in ("status", "hard_assertion_failures", "rubric", "final_response")}
    result["metrics"] = {key: (row.get("metrics") or {}).get(key) for key in
                         ("success", "failure_class", "first_failure_stage", "error", "tool_calls", "judge_error")}
    return {"reproduced": record["reproduced"], "reason": record["reason"],
            "symptom_excerpts": record["symptom_excerpts"], "result": result, "evidence": row.get("evidence")}


def historical_sources(finding: dict, target: str, observed: dict) -> set[str]:
    """Require actual recorded failures, with the cited symptom for a benchmark defect."""
    domain = finding["key"]["domain"]
    sources = set()
    for row in observed[target]["observations"]:
        success, failure_class, eligible = status_fields(row)
        if success is not False or not row.get("source") or row.get("status") == "judge_error":
            continue
        if domain == "benchmark":
            trace = row.get("trace")
            if not policy.symptom_matches(finding["cluster"]["symptom"], row, [trace] if isinstance(trace, dict) else []):
                continue
        else:
            if domain == "agent" and (not eligible or failure_class in ("environment", "evaluation", "skipped")):
                continue
            if not any(row.get(k) for k in ("trace", "history", "hard_assertion_failures", "final_response",
                                            "environment_state")):
                continue
        sources.add(row["source"])
    return sources


def audit_scope_supported(finding: dict, targets: list[str], observed: dict) -> bool:
    """Recheck the evidence for the exact subset the auditor kept."""
    verification = finding["verification"]
    if verification == "rerun":
        recheck = finding["cluster"]["recheck"]
        if recheck["target"] not in targets:
            return False
    sources = set()
    for target in targets:
        if (verification == "persistent" and finding["key"]["domain"] != "external"
                and finding["tasks"].get(target, {}).get("environment") not in HARDWARE_ENVIRONMENTS):
            return False
        if target in finding.get("reproduced_targets", []):
            continue
        matches = historical_sources(finding, target, observed)
        if not matches:
            return False
        sources.update(matches)
    if verification == "rerun" and not finding["reproduced_targets"]:
        # Only a flakiness check may yield a passing rerun. Require repeated evidence on that same task.
        return (recheck["kind"] == "flakiness"
                and len(historical_sources(finding, recheck["target"], observed)) >= policy.PERSISTENT_RUNS)
    return verification != "persistent" or len(sources) >= policy.PERSISTENT_RUNS


def plan_verification(finding: dict, observed: dict, tasks: dict) -> None:
    """Use existing records unless diagnosis specifies a testable question and an eligible target."""
    targets = finding["key"]["targets"]
    check = finding["cluster"]["recheck"]
    external = finding["key"]["domain"] == "external"
    if check["kind"] != "none":
        if external or not all(observed[t]["can_rerun"] for t in targets):
            finding.update(status="insufficient_evidence", reason="The requested check cannot run in this environment")
            return
        finding.update(verification="rerun", status="reproduce")
        return

    if external or all(tasks.get(t, {}).get("environment") in HARDWARE_ENVIRONMENTS for t in targets):
        finding["verification"] = "persistent"
        if finding["failing_runs"] < policy.PERSISTENT_RUNS:
            finding.update(status="not_persistent", reason="Fewer than two failing daily runs")
            return
    elif all(observed[t]["can_rerun"] for t in targets):
        finding["verification"] = "daily"
    else:
        finding.update(status="insufficient_evidence", reason="Missing task definition or mixed execution requirements")
        return
    if not audit_scope_supported(finding, targets, observed):
        finding.update(status="insufficient_evidence", reason="Daily evidence does not establish the reported failure")
        return
    finding["status"] = "audit"


def cite_artifacts(verdict: dict, finding: dict, out: Path, details: dict[str, str]) -> dict:
    """Rewrite paths from the audit's temporary workspace into ones a developer can find.

    Fresh attempts are staged as attempts/<digest>; in the uploaded artifact they live
    under finding-N/reproduction-runs/. Historical detail files are not uploaded, so they
    are named by the task whose daily observations they hold.
    """
    replacements = {}
    for record in finding.get("reproduction", {}).values():
        directory = (record.get("row") or {}).get("evidence")
        if directory:
            replacements["attempts/" + policy.digest(directory)[:20]] = Path(directory).relative_to(out).as_posix()
    for target in finding["key"]["targets"]:
        replacements[details[target]] = f"daily-run observations of {target}"
    def rewrite(value):
        if isinstance(value, str):
            for staged, cited in replacements.items():
                value = value.replace(staged, cited)
            return value
        return [rewrite(item) for item in value] if isinstance(value, list) else value
    return {key: rewrite(value) for key, value in verdict.items()}


def screen(cluster: dict, failures: list[dict], evaluation_issues: set[str], tracked: set[str]) -> dict:
    """Mechanical evidence checks; raise InvalidFinding rather than file an unsupported issue."""
    domain = policy.domain_of(cluster)
    observed = {f["key"]: f for f in failures}
    targets = list(dict.fromkeys(cluster["targets"]))
    if not targets or any(t not in observed for t in targets):
        raise policy.InvalidFinding("Targets must be failures observed in the daily window")
    if domain == "agent":
        # The diagnosis's own evaluator/environment attributions are binding for agent findings.
        targets = [t for t in targets if t not in evaluation_issues]
        if not targets:
            raise policy.InvalidFinding("Every target was attributed to the evaluator or environment")
        if not all(observed[t]["agent_eligible"] for t in targets):
            raise policy.InvalidFinding("Agent findings need agent-eligible failures")
    if domain == "benchmark":
        policy.validate_symptom(cluster.get("symptom"))
    check = cluster["recheck"]
    if check["kind"] == "none":
        if check["target"] or check["reason"].strip():
            raise policy.InvalidFinding("A daily-evidence finding must leave the recheck target and reason empty")
    elif check["target"] not in targets or not check["reason"].strip():
        raise policy.InvalidFinding("A rerun needs a screened target and a specific reason")
    paths = [p for p in dict.fromkeys(cluster["source_paths"]) if policy.source_path(p) and p in tracked]
    if not paths:
        raise policy.InvalidFinding("Finding cites no existing repository source file")
    if not any(ref.strip() for ref in cluster["evidence"]):
        raise policy.InvalidFinding("Finding cites no evidence")
    return {"domain": domain, "targets": targets, "source_paths": paths}


def diagnosis_coverage(failures: list[dict], diagnosis: dict, findings: list[dict]) -> dict:
    """Only screened candidates and explicit evidence-based dispositions count."""
    details = {f["key"]: detail_file(i) for i, f in enumerate(failures, 1)}
    mentioned = {t for cluster in diagnosis["clusters"] for t in cluster["targets"]}
    reviewed = {t for finding in findings if "key" in finding for t in finding["key"]["targets"]}
    for item in diagnosis["evaluation_issues"]:
        mentioned.add(item["task"])
        path = details.get(item["task"])
        if path and item["reason"].strip() and path in item["evidence"]:
            reviewed.add(item["task"])
    for item in diagnosis["insufficient_evidence"]:
        mentioned.add(item["task"])
        if item["reason"].strip() and details.get(item["task"]) == item["detail_file"]:
            reviewed.add(item["task"])
    return {"total": len(details), "reviewed": len(reviewed & details.keys()),
            "missing": sorted(details.keys() - reviewed), "unexpected": sorted(mentioned - details.keys())}


def screen_diagnosis(failures: list[dict], diagnosis: dict, tracked: set[str],
                     prior_evaluations: set[str]) -> tuple[list[dict], dict]:
    """Screen each pass against its own task index and detail file numbering."""
    evaluation_issues = prior_evaluations | {item["task"] for item in diagnosis["evaluation_issues"]}
    findings = []
    for cluster in diagnosis["clusters"]:
        finding = {"title": cluster["title"], "cluster": cluster, "status": "report_only"}
        findings.append(finding)
        if policy.domain_of(cluster) == "unknown" or cluster["judge_review"] != "supported":
            finding["reason"] = "Diagnosis did not establish a supported cause"
            continue
        try:
            checked = screen(cluster, failures, evaluation_issues, tracked)
        except policy.InvalidFinding as exc:
            finding.update({"status": "invalid", "reason": str(exc)})
            continue
        finding["key"] = policy.finding_key(checked["domain"], checked["targets"])
        finding["source_paths"] = checked["source_paths"]
    return findings, diagnosis_coverage(failures, diagnosis, findings)


def diagnose(out: Path, repo: Path, payload: dict, tracked: set[str], deadline: float,
             image_root: Path) -> tuple[list[dict], dict]:
    """Give unaccounted tasks one separate review within the original diagnosis budget."""
    deadline = min(deadline, time.monotonic() + REVIEW_SECONDS)
    diagnosis = ask(out, "diagnosis", repo, payload, DIAGNOSIS_PROMPT, review.DIAGNOSIS, deadline,
                    image_root=image_root)
    failures = payload["failures"]
    findings, coverage = screen_diagnosis(failures, diagnosis, tracked, set())
    if not coverage["missing"] or coverage["unexpected"]:
        return findings, coverage

    missing = set(coverage["missing"])
    subset = [f for f in failures if f["key"] in missing]
    # Retain the order that determines detail_file numbers in the follow-up workspace.
    followup = {"tasks": [f["key"] for f in subset], "reviewed": 0}
    coverage["followup"] = followup
    usage_path = out / "diagnosis-usage.json"
    usage = evidence.read_json(usage_path) if usage_path.is_file() else {}
    used = usage.get("num_turns")
    if type(used) is not int or used <= 0:
        followup["reason"] = "Skipped because diagnosis turn usage is unavailable"
        return findings, coverage
    remaining = review.turn_limit() - used
    if remaining < review.MIN_TURNS or deadline - time.monotonic() < MIN_REVIEW_SECONDS:
        followup["reason"] = "Skipped because too few diagnosis turns or too little time remained"
        return findings, coverage

    followup["max_turns"] = remaining
    retry = {"failures": subset, "configuration": payload["configuration"], "base_sha": payload["base_sha"],
             "existing_issues": [i for i in payload["existing_issues"] if missing.intersection(i["targets"])]}
    try:
        result = ask(out, "diagnosis-followup", repo, retry, DIAGNOSIS_PROMPT, review.DIAGNOSIS, deadline,
                     image_root=image_root, max_turns=remaining)
    except InterruptedError:
        raise
    except (ValueError, RuntimeError, OSError, subprocess.SubprocessError) as exc:
        followup["reason"] = evidence.sanitize(f"Follow-up failed: {exc}")
        return findings, coverage
    prior = {item["task"] for item in diagnosis["evaluation_issues"]}
    extra, checked = screen_diagnosis(subset, result, tracked, prior)
    if checked["unexpected"]:
        followup.update({"reason": "Rejected out-of-scope follow-up", "unexpected": checked["unexpected"]})
        return findings, coverage
    followup["reviewed"] = checked["reviewed"]
    coverage["reviewed"] += checked["reviewed"]
    coverage["missing"] = checked["missing"]
    for finding in extra:
        finding["diagnosis"] = "diagnosis-followup.json"
    return findings + extra, coverage


def rerun_findings(repo: Path, out: Path, state: dict, observed: dict, deadline: float,
                   errors: list[str]) -> None:
    pending = [f for f in state["findings"] if f["status"] == "reproduce"]
    state["reruns"] = []
    if not pending:
        return
    image = f"aico-auto-improve:{policy.digest(state['source'])[:20]}"
    environments = {f["tasks"][f["cluster"]["recheck"]["target"]]["environment"] for f in pending}
    attempts = {}
    build_started = False
    try:
        try:
            execution.require_configuration()
            progress("build daemon image for selected reruns")
            build_started = True
            execution.prepare(repo, image, environments, out / "build", deadline - time.monotonic())
        except InterruptedError:
            raise
        except (ValueError, RuntimeError, OSError, subprocess.SubprocessError) as exc:
            reason = evidence.sanitize(f"Rerun preparation failed: {exc}")
            errors.append(reason)
            for finding in pending:
                finding.update(status="execution_error", reason=reason)
            return
        for finding in pending:
            check = finding["cluster"]["recheck"]
            target = check["target"]
            domain = finding["key"]["domain"]
            cache = (target, domain)
            if cache not in attempts:
                # Benchmark symptoms must remain visible. Only agent findings retry failed judge calls.
                progress(f"finding {finding['number']}: rerun {target} ({check['kind']})")
                directory = out / f"finding-{finding['number']}" / "reproduction-runs" / policy.digest(target)[:12] / "1"
                state["reruns"].append({"target": target, "domain": domain, "kind": check["kind"]})
                try:
                    row = execution.run_task(repo, target, 1, image, directory, deadline=deadline,
                                             rejudge=domain == "agent")
                    traces = [evidence.read_json(p) for p in sorted(Path(row["evidence"]).glob("tasks/**/trace.json"))]
                    attempts[cache] = {"row": row, "traces": traces}
                except InterruptedError:
                    raise
                except (ValueError, RuntimeError, OSError, subprocess.SubprocessError) as exc:
                    reason = evidence.sanitize(f"{target}: {exc}")
                    errors.append(reason)
                    attempts[cache] = {"error": reason}
            attempt = attempts[cache]
            if "error" in attempt:
                finding.update(status="execution_error", reason=attempt["error"])
                continue
            row = attempt["row"]
            result = policy.reproduction(domain, row, finding["cluster"]["symptom"], attempt["traces"])
            finding["reproduction"] = {target: {**result, "row": row}}
            finding["reproduced_targets"] = [target] if result["reproduced"] else []
            if (result["reproduced"] or (check["kind"] == "flakiness" and status_fields(row)[0] is True
                    and len(historical_sources(finding, target, observed)) >= policy.PERSISTENT_RUNS)):
                finding["status"] = "audit"
            else:
                finding.update(status="not_reproduced", reason=f"Targeted check was inconclusive: {result['reason']}")
    finally:
        if build_started:
            warning = execution.remove_images([image])
            if warning:
                state["warnings"].append(warning)


def citations_match(verdict: dict, finding: dict, details: dict[str, str]) -> bool:
    """A batch must never let a different finding's evidence support this verdict."""
    refs = "\n".join(verdict["evidence"])
    cited = set(re.findall(r"details/failure-\d+\.json\b", refs))
    if cited != {details[t] for t in verdict["targets"]}:
        return False
    attempts = finding.get("reproduction", {})
    cited_attempts = set(re.findall(r"attempts/([^/\s]+)/", refs))
    if not attempts:
        return not cited_attempts
    [attempt] = attempts.values()
    directory = attempt["row"]["evidence"]
    digest = policy.digest(directory)[:20]
    root = Path(directory)
    traces = list(root.glob("tasks/**/trace.json"))
    files = traces or [root / "results.jsonl"]
    return cited_attempts == {digest} and any(
        p.is_file() and f"attempts/{digest}/{p.relative_to(root).as_posix()}" in refs for p in files)


def apply_audit(finding: dict, verdict: dict, details: dict[str, str], observed: dict, tracked: set[str],
                feedback: list[dict], trusted: set[str], out: Path) -> None:
    scoped = list(dict.fromkeys(verdict["targets"]))
    finding["audit"] = {"verdict": verdict["verdict"], "reason": verdict["reason"]}
    if verdict["verdict"] != "confirmed":
        finding.update(status=verdict["verdict"], reason=verdict["reason"])
        return

    locations = []
    for value in verdict["code_locations"]:
        parsed = policy.code_location(value)
        if parsed and parsed[0] in tracked:
            locations.append(f"{parsed[0]}:{parsed[1]}" if parsed[1] else parsed[0])
    required = ("title", "summary", "impact", "expected", "actual", "root_cause", "reason")
    if (not locations or not any(c.strip() for c in verdict["acceptance_criteria"])
            or not all(verdict[k].strip() for k in required)):
        finding.update(status="insufficient_evidence", reason="Audit lacks existing code locations or issue content")
    elif not scoped or not set(scoped) <= set(finding["key"]["targets"]):
        finding.update(status="insufficient_evidence", reason="Audit confirmed missing or unrelated targets")
    elif not citations_match(verdict, finding, details) or not audit_scope_supported(finding, scoped, observed):
        finding.update(status="insufficient_evidence", reason="Audit evidence does not match the confirmed targets")
    else:
        issue = cite_artifacts(verdict, finding, out, details)
        rescope(finding, scoped, list(observed.values()), feedback, trusted, out)
        finding.update(status="confirmed", issue=issue, code_locations=list(dict.fromkeys(locations)))


def audit_findings(repo: Path, out: Path, state: dict, observed: dict, tracked: set[str], feedback: list[dict],
                   trusted: set[str], image_root: Path, deadline: float, errors: list[str]) -> None:
    """Audit multiple hypotheses independently of diagnosis, sharing evidence and source reads."""
    pending = [f for f in state["findings"] if f["status"] == "audit"]
    existing = compact_issues(feedback, trusted)
    for offset in range(0, len(pending), AUDIT_BATCH_SIZE):
        batch = pending[offset:offset + AUDIT_BATCH_SIZE]
        name = f"audit-batch-{offset // AUDIT_BATCH_SIZE + 1}"
        expected = {f"finding-{f['number']}": f for f in batch}
        targets = sorted({t for f in batch for t in f["key"]["targets"]})
        details = {t: detail_file(i) for i, t in enumerate(targets, 1)}
        candidates = []
        for ident, finding in expected.items():
            finding["audit_batch"] = name
            # Drop diagnosis-local citations. The auditor gets its own shared index of original records.
            candidates.append({"finding_id": ident, "targets": finding["key"]["targets"],
                               "domain": finding["key"]["domain"], "verification": finding["verification"],
                               "source_paths": finding["source_paths"], "tasks": finding["tasks"],
                               **{k: finding["cluster"][k] for k in ("title", "cause", "fix_target", "symptom", "recheck")},
                               "reproduction": {t: audit_attempt(r) for t, r in finding.get("reproduction", {}).items()}})
        payload = {"findings": candidates, "failures": [observed[t] for t in targets],
                   "base_sha": state["base_sha"], "execution_ref": state["execution_ref"],
                   "existing_issues": [i for i in existing if set(targets).intersection(i["targets"])]}
        schema = review.AuditBatchSchema(candidates)
        try:
            response = ask(out, name, repo, payload, AUDIT_PROMPT, schema, deadline, image_root=image_root)
        except InterruptedError:
            raise
        except (ValueError, RuntimeError, OSError, subprocess.SubprocessError) as exc:
            reason = evidence.sanitize(f"{name} failed: {exc}")
            errors.append(reason)
            for finding in batch:
                finding.update(status="audit_error", reason=reason)
            continue

        by_id = {}
        for item in response["audits"]:
            # Count competing verdicts before accepting any task key as a finding ID.
            by_id.setdefault(schema.owner(item["finding_id"]), []).append(item)
        if by_id.keys() - expected.keys():
            errors.append(f"{name} returned unknown finding IDs")
        for ident, finding in expected.items():
            matches = by_id.get(ident, [])
            if len(matches) != 1:
                reason = f"{name} expected one verdict for {ident}, received {len(matches)}"
            elif schema.resolve(matches[0]) != ident:
                reason = f"{name} returned a task key inconsistent with the targets for {ident}"
            else:
                verdict = matches[0]
                if verdict["finding_id"] != ident:
                    finding["audit_task_key"] = verdict["finding_id"]
                    verdict = {**verdict, "finding_id": ident}
                apply_audit(finding, verdict, details, observed, tracked, feedback, trusted, out)
                continue
            finding.update(status="audit_error", reason=reason)
            errors.append(reason)


def run(repo: Path, source_dir: Path, out: Path) -> dict:
    source = evidence.read_json(source_dir / "source.json")
    sources = source.get("sources", [source])
    for entry in sources:
        policy.require_main_branch(entry["run"].get("head_branch", ""))
    identities = [evidence.source_identity(str(s["run"]["id"]), str(s["run"].get("run_attempt", 1))) for s in sources]
    identity = "__".join(identities)
    base = git(repo, "rev-parse", "HEAD")
    # Local/branch tests retain their identity and can never masquerade as a main run.
    execution_ref = os.environ.get("GITHUB_REF", "local")
    if execution_ref != "local" and not execution_ref.startswith("refs/heads/"):
        raise ValueError("Auto-improve execution requires a repository branch")
    deadline = time.monotonic() + int(os.environ.get("AUTO_IMPROVE_TIMEOUT_SECONDS", "7200"))
    tasks = evidence.catalog_tasks(repo)
    excluded_judge_errors = {}
    failures, warnings = evidence.source_failures_window(
        source_dir, [tuple(i.split("-")) for i in identities], tasks,
        excluded_judge_errors=excluded_judge_errors,
        empty=frozenset(source.get("empty_artifacts", [])))
    # Agent eligibility comes from failed observations only: a passing day says nothing
    # about whether the failing ones were the agent's fault.
    for failure in failures:
        task = tasks.get(failure["key"], {})
        failure["can_rerun"] = bool(task.get("runnable") and task.get("environment") in ("isolated", "mobilegym"))
        failure["agent_eligible"] = any(o["agent_eligible"] for o in failure["observations"]
                                        if status_fields(o)[0] is not True)
    warnings += [f"Missing artifact for source {s}" for s in source.get("missing_artifacts", [])]
    # Missing artifacts are not part of the identity; dashboard-only runs executed no task.
    window_runs = len(identities) - len(source.get("empty_artifacts", []))
    history = evidence.read_json(source_dir / "history.json") if (source_dir / "history.json").is_file() else {}
    feedback = evidence.read_json(source_dir / "feedback.json") if (source_dir / "feedback.json").is_file() else []
    trusted = trusted_authors()
    max_new = int(os.environ.get("AUTO_IMPROVE_MAX_ISSUES", str(policy.DEFAULT_MAX_NEW_ISSUES)))
    state = {"schema": 2, "source": identity, "source_sha": sources[-1]["run"]["head_sha"],
             "sources": [{"identity": i, "sha": s["run"]["head_sha"], "date": str(s["run"].get("created_at", ""))[:10]}
                         for i, s in zip(identities, sources)],
             "base_sha": base, "base_branch": policy.BASE_BRANCH, "execution_ref": execution_ref,
             "repository_url": (f"{os.environ.get('GITHUB_SERVER_URL', 'https://github.com')}/"
                                f"{os.environ['GITHUB_REPOSITORY']}" if os.environ.get("GITHUB_REPOSITORY") else ""),
             "warnings": warnings, "findings": [], "status": "running", "max_new_issues": max_new,
             "excluded_judge_errors": excluded_judge_errors,
             "empty_sources": source.get("empty_artifacts", []),
             "configuration": {k: v for k, v in execution.benchmark_environment().items()
                               if k.endswith(("_MODEL", "_BASE_URL", "_PROVIDER"))}}
    out.mkdir(parents=True, exist_ok=False)
    write(out / "manifest.json", state)
    write(out / "source-window.json", source)
    try:
        if not failures:
            state["status"] = "no_failures" if not warnings else "insufficient_evidence"
            return state
        tracked = tracked_files(repo)
        observed = {f["key"]: f for f in failures}
        existing_issues = compact_issues(feedback, trusted)
        payload = {"failures": failures, "history": history, "existing_issues": existing_issues, "base_sha": base,
                   "configuration": state["configuration"]}
        findings, coverage = diagnose(out, repo, payload, tracked, deadline, source_dir / "benchmark/runs")
        state.update({"findings": findings, "diagnosis_coverage": coverage})
        for number, finding in enumerate(findings, 1):
            finding["number"] = number
            if "key" not in finding:
                continue
            key = finding["key"]
            finding.update({"signature": policy.digest(key)[:24],
                            "failing_runs": policy.failing_runs(failures, key["targets"]), "window_runs": window_runs,
                            "runs_by_target": {t: observed[t]["run_count"] for t in key["targets"]},
                            "failures_by_target": {t: policy.failing_runs(failures, [t]) for t in key["targets"]},
                            "tasks": {t: {k: tasks[t].get(k) for k in
                                          ("suite", "environment", "case_id", "execution_mode", "target_platform")}
                                      for t in key["targets"] if t in tasks}})
            write_observations(out, finding, failures)
            plan = policy.plan_issue(key, feedback, trusted)
            finding["plan"] = plan
            if plan["action"] == "suppress":
                finding.update({"status": "suppressed", "reason": f"Rejected earlier in #{plan['number']}"})
                continue
            plan_verification(finding, observed, tasks)
        if coverage["unexpected"]:
            state["status"] = "blocked"
            state["error"] = "Unexpected diagnosis targets. Check diagnosis_coverage in manifest.json."
            return state
        if coverage["missing"]:
            warnings.append(f"Diagnosis missed {len(coverage['missing'])} tasks. The window remains eligible for retry.")
        execution_errors = []
        rerun_findings(repo, out, state, observed, deadline, execution_errors)
        audit_findings(repo, out, state, observed, tracked, feedback, trusted, source_dir / "benchmark/runs",
                       deadline, execution_errors)
        drafts = decide(findings, max_new, state, out)
        write(out / "issues.json", drafts)
        if execution_errors:
            # Keep confirmed drafts even if a different reproduction or audit failed.
            state.setdefault("warnings", []).extend(execution_errors)
            state["status"] = "blocked"
        elif coverage["missing"]:
            state["status"] = "partial" if drafts else "blocked"
        else:
            state["status"] = "completed"
        return state
    except BaseException as exc:
        state.update({"status": "interrupted" if isinstance(exc, (InterruptedError, KeyboardInterrupt)) else "error",
                      "error": str(exc)})
        raise
    finally:
        for finding in state["findings"]:
            for record in finding.get("reproduction", {}).values():
                record.pop("row", None)
        usage = []
        for path in sorted(out.glob("**/*-usage.json")):
            record = evidence.read_json(path)
            usage.append({"stage": path.relative_to(out).as_posix(), **record})
        state["review_usage"] = usage
        state["review_cost"] = policy.review_cost_summary(usage)
        write(out / "manifest.json", state)
        summarize(state, out)


def decide(findings: list[dict], max_new: int, state: dict, out: Path) -> list[dict]:
    """Turn confirmed findings into create/comment drafts, deduplicated and capped."""
    run_url = os.environ.get("AUTO_IMPROVE_RUN_URL", "")
    drafts, claimed = [], []
    confirmed = [f for f in findings if f["status"] == "confirmed"]
    for finding in sorted(confirmed, key=policy.rank):
        key, plan = finding["key"], finding["plan"]
        if plan["action"] == "suppress":
            # The audit narrowed the finding onto tasks a person already rejected.
            finding.update({"status": "suppressed", "reason": f"Rejected earlier in #{plan['number']}"})
            continue
        overlap = next((c for c in claimed if c["key"]["domain"] == key["domain"]
                        and set(c["key"]["targets"]) & set(key["targets"])), None)
        if overlap:
            finding.update({"status": "duplicate", "reason": f"Same tasks as finding {overlap['number']} in this run"})
            continue
        if plan["action"] == "create" and sum(d["action"] == "create" for d in drafts) >= max_new:
            finding.update({"status": "over_limit", "reason": f"More than {max_new} new issues in one run"})
            continue
        finding.update({"status": "update_ready" if plan["action"] == "comment" else "issue_ready",
                        "regression_of": plan.get("regression_of", [])})
        # Both texts are rendered: the publisher rechecks current issues and may switch actions.
        drafts.append({"action": plan["action"], "number": plan.get("number"), "finding": finding["number"],
                       "key": key, "title": issues.title(finding), "labels": issues.labels(finding),
                       "body": issues.body(finding, state, run_url),
                       "observation": issues.observation(finding, state, run_url)})
        claimed.append(finding)
    rendered = out / "issues"
    rendered.mkdir(exist_ok=True)
    for index, draft in enumerate(drafts, 1):
        text = (f"# {draft['title']}\n\n{draft['body']}" if draft["action"] == "create"
                else f"# Comment on #{draft['number']}\n\n{draft['observation']}")
        (rendered / f"{index:02d}-{draft['action']}.md").write_text(text + "\n")
    return drafts


def summarize(state: dict, out: Path) -> None:
    lines = ["# Benchmark auto-improve", "", f"Source: `{state['source']}`; base: `{state['base_sha']}`.", "",
             f"Execution status: **{state['status']}**. New issue drafts: "
             f"{sum(f['status'] == 'issue_ready' for f in state['findings'])}; updates: "
             f"{sum(f['status'] == 'update_ready' for f in state['findings'])}.", ""]
    excluded = sum(state.get("excluded_judge_errors", {}).values())
    lines.append(f"Excluded benchmark judge errors: {excluded} attempts.")
    batches = {f["audit_batch"] for f in state["findings"] if "audit_batch" in f}
    lines.append(f"Targeted reruns: {len(state.get('reruns', []))}. Independent audit batches: {len(batches)}.")
    coverage = state.get("diagnosis_coverage", {})
    followup = coverage.get("followup")
    if coverage:
        lines.append(f"Diagnosis coverage: {coverage['reviewed']}/{coverage['total']} tasks.")
        if followup:
            lines.append(f"Follow-up coverage: {followup['reviewed']}/{len(followup['tasks'])} tasks.")
            if followup.get("reason"):
                lines.append(followup["reason"])
        if coverage["missing"]:
            lines.append("Window remains open. Unreviewed tasks: " + ", ".join(f"`{t}`" for t in coverage["missing"]))
    lines.append("")
    cost = state.get("review_cost") or {}
    if cost.get("total_sessions"):
        estimate = f"${cost['estimated_cost_usd']:.3f}" if cost["estimated_cost_usd"] is not None else "unavailable"
        lines += [f"Review model estimated cost: {estimate}; reported for {cost['measured_sessions']}/"
                  f"{cost['total_sessions']} sessions. CLI estimate, not a provider invoice.", ""]
    if (out / "diagnosis.json").is_file():
        lines += ["**Initial diagnosis**", "", evidence.read_json(out / "diagnosis.json")["summary"], ""]
    if followup and not followup.get("reason") and (out / "diagnosis-followup.json").is_file():
        lines += ["**Follow-up**", "", evidence.read_json(out / "diagnosis-followup.json")["summary"], ""]
    for finding in state["findings"]:
        lines.append(f"- {finding['title']}: **{finding['status']}**")
        if finding.get("verification") == "rerun":
            check = finding["cluster"]["recheck"]
            lines.append(f"  Requested check of `{check['target']}` ({check['kind']}): {check['reason']}")
        if finding.get("reason"):
            lines.append(f"  {finding['reason']}")
    if state.get("error"):
        lines += ["", f"Error: {state['error']}"]
    (out / "summary.md").write_text("\n".join(lines) + "\n")


def cli() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    def interrupted(signum, frame):
        raise InterruptedError(f"Workflow interrupted by signal {signum}")
    signal.signal(signal.SIGTERM, interrupted)
    state = run(args.repo.resolve(), args.source.resolve(), args.out.resolve())
    if os.environ.get("GITHUB_OUTPUT"):
        with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
            stream.write(f"ready={sum(f['status'] in PUBLISHABLE for f in state['findings'])}\n")
    return 1 if state["status"] in {"blocked", "error", "interrupted", "insufficient_evidence"} else 0


if __name__ == "__main__":
    raise SystemExit(cli())
