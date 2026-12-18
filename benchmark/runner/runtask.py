from __future__ import annotations
import base64
import dataclasses as dc
import json
import shutil
import time
from pathlib import Path
from typing import Any, Callable

from PIL import Image

from runner.agent_client import AgentClient, AgentRequestError, AgentTimeoutError
from runner.assertions import (
    evaluate_environment_state_assertions,
    evaluate_expected_answer,
    evaluate_expected_recalled_memory_ids,
    evaluate_hard_assertions,
    evaluate_trace_observations,
)
from runner.capture import take_environment_screenshot
from runner.environment_state import read_environment_state
from runner.judge import judge_task, JudgeConfig, check_preconditions
from runner.metrics import derive_episode_metrics, derive_history_metrics
from runner.models import HardAssertionFailure, HardAssertionResults, RubricVerdict, TaskResult
from runner.recovery import DEFAULT_ENVIRONMENT_SETUP_TIMEOUT_SEC, prepare_task_isolation, recover_agent_after_timeout
from runner.reset import ResetError, SetupAssertionError, assert_memory_results, read_memory_results
from runner.suite import Suite, TaskSpec, effective_mock_environment
from runner.trace import (
    apply_episode_tool_evidence,
    created_agent_task_ids,
    episode_tool_messages,
    extract_trace,
    human_handoff_requested,
    merge_delegated_episode,
    merge_delegated_history,
    tool_execution_history,
    tool_result_evidence,
)
from runner.report import now_iso


def _attempt_metric_defaults() -> dict[str, Any]:
    return {
        "success": None,
        "agent_eligible": False,
        "failure_class": None,
        "quality_score": None,
        "task_wall_ms": None,
        "setup_ms": None,
        "tool_calls": None,
        "device_actions": None,
        "llm_calls": None,
        "llm_time_ms": None,
        "vision_llm_time_ms": None,
        "time_to_first_token_ms": None,
        "device_execution_ms": None,
        "screenshot_capture_ms": None,
        "screenshot_capture_source": None,
        "input_tokens": None,
        "output_tokens": None,
        "total_tokens": None,
        "cached_input_tokens": None,
        "reasoning_tokens": None,
        "cost_usd": None,
        "cost_source": None,
        "tool_errors": None,
        "replan_count": None,
        "retry_count": None,
        "recovery_attempted": False,
        "recovery_succeeded": None,
        "first_failure_stage": None,
        "failure_event_ref": None,
    }


def skipped_task_result(
    suite: Suite,
    task: TaskSpec,
    attempt: int,
    artifact_dir: Path,
    run_id: str,
    error: str,
) -> TaskResult:
    artifact_dir.mkdir(parents=True, exist_ok=True)
    started = now_iso()
    return TaskResult(
        suite=suite.name,
        run_id=run_id,
        task_id=task.id,
        category=task.category,
        attempt=attempt,
        status="skipped",
        rubric=[],
        rubric_pass_count=0,
        rubric_total=sum(item.scope == "outcome" for item in task.rubric),
        artifact_dir=str(artifact_dir),
        started_at=started,
        finished_at=started,
        task_prompt=f"{suite.prompt_prefix.rstrip()}\n\n{task.prompt}".strip(),
        description_for_judge=task.description_for_judge,
        rubric_spec=[dc.asdict(r) for r in task.rubric],
        metrics={
            **_attempt_metric_defaults(),
            "error": error,
            "success": None,
            "agent_eligible": False,
            "failure_class": "skipped",
            "first_failure_stage": "setup",
        },
    )


def _set_outcome_metrics(
    result: TaskResult,
    *,
    success: bool | None,
    eligible: bool,
    failure_class: str | None = None,
    stage: str | None = None,
    evidence_ref: str | None = None,
) -> None:
    result.metrics["success"] = success
    result.metrics["agent_eligible"] = eligible
    result.metrics["failure_class"] = failure_class
    if success is True:
        result.metrics["first_failure_stage"] = None
        result.metrics["failure_event_ref"] = None
        return
    if stage is not None:
        result.metrics["first_failure_stage"] = stage
    if evidence_ref is not None:
        result.metrics["failure_event_ref"] = evidence_ref


def _failure_stage(result: TaskResult) -> str:
    recorded_stage = str(result.metrics.get("first_failure_stage") or "")
    if recorded_stage and recorded_stage != "unknown":
        return recorded_stage
    return "unknown"


def evaluate_task_history(
    *,
    suite: Suite,
    task: TaskSpec,
    history: list[dict[str, Any]],
    attempt: int,
    artifact_dir: Path,
    judge_cfg: JudgeConfig | None,
    judge_cache_dir: Path | None,
    run_id: str,
    timed_out: bool,
    metrics: dict[str, Any] | None = None,
    pre_screenshot: Path | None = None,
    post_screenshot: Path | None = None,
    started_at: str | None = None,
    started_mono: float | None = None,
    episode: dict[str, Any] | None = None,
    memory_state: list[dict[str, Any]] | None = None,
    memory_state_error: str = "",
) -> TaskResult:
    artifact_dir.mkdir(parents=True, exist_ok=True)
    outcome_rubric = [item for item in task.rubric if item.scope == "outcome"]
    started = started_at or now_iso()
    base = TaskResult(
        suite=suite.name,
        run_id=run_id,
        task_id=task.id,
        category=task.category,
        attempt=attempt,
        status="failed",
        rubric=[],
        rubric_pass_count=0,
        rubric_total=sum(item.scope == "outcome" for item in task.rubric),
        artifact_dir=str(artifact_dir),
        started_at=started,
        task_prompt=f"{suite.prompt_prefix.rstrip()}\n\n{task.prompt}".strip(),
        description_for_judge=task.description_for_judge,
        rubric_spec=[dc.asdict(r) for r in task.rubric],
        metrics={**_attempt_metric_defaults(), **(metrics or {})},
    )
    (artifact_dir / "history.json").write_text(
        json.dumps(history, ensure_ascii=False, indent=2), encoding="utf-8")
    if episode is not None:
        (artifact_dir / "episode.json").write_text(
            json.dumps(episode, ensure_ascii=False, indent=2),
            encoding="utf-8",
        )
    execution_history = tool_execution_history(history, episode)
    trace = extract_trace(execution_history)
    episode_evidence_applied = apply_episode_tool_evidence(trace, episode)
    base.metrics["episode_tool_evidence"] = "applied" if episode_evidence_applied else "unavailable"
    events_incomplete = (
        (isinstance(episode, dict) and episode.get("events_incomplete") is True)
        or (bool(base.metrics.get("delegated_task_ids")) and episode is None)
    )
    if events_incomplete:
        base.metrics["events_incomplete"] = True
    handoff = human_handoff_requested(execution_history)
    base.metrics["human_handoff_requested"] = handoff
    if episode and isinstance(episode.get("outcome"), dict):
        episode_answer = episode["outcome"].get("final_answer")
        if not trace.final_response and not handoff and isinstance(episode_answer, str):
            trace.final_response = episode_answer
            base.metrics["final_response_source"] = "episode.outcome.final_answer"

    recorded_task_wall = base.metrics.get("task_wall_ms")
    if isinstance(recorded_task_wall, (int, float)) and not isinstance(recorded_task_wall, bool):
        wall_ms = int(recorded_task_wall)
    elif started_mono is None:
        wall_ms = None
    else:
        wall_ms = int((time.monotonic() - started_mono) * 1000)
    if suite.trace_observations:
        observation_results = evaluate_trace_observations(
            trace,
            suite.trace_observations,
        )
        base.metrics["trace_observations"] = [
            {
                "id": item.id,
                "description": item.description,
                "passed": item.passed,
                "reason": item.reason,
            }
            for item in observation_results
        ]
    trace_dict = {
        "tool_calls": [dc.asdict(tc) for tc in trace.tool_calls],
        "tool_results": tool_result_evidence(execution_history),
        "final_response": trace.final_response,
        "total_tool_calls": trace.total_tool_calls,
    }
    if task.memory_assertions is not None:
        # Harness observations are evidence, not Agent tool calls.
        trace_dict["memory_state"] = memory_state
        trace_dict["memory_assertions"] = task.memory_assertions
    last_shot_path = post_screenshot if post_screenshot is not None and post_screenshot.exists() else None
    base.metrics.update(derive_history_metrics(history))
    base.metrics.update(derive_episode_metrics(episode))
    if base.metrics.get("delegated_task_ids") and episode is None:
        # Delegated runs without any retrieved episode cannot report
        # foreground-only public history usage/cost/event totals as complete.
        for key in (
            "input_tokens",
            "output_tokens",
            "total_tokens",
            "cached_input_tokens",
            "reasoning_tokens",
            "llm_calls",
            "llm_time_ms",
            "vision_llm_calls",
            "vision_llm_time_ms",
            "cost_usd",
            "cost_source",
            "device_actions",
            "device_execution_ms",
            "tool_errors",
            "replan_count",
        ):
            base.metrics[key] = None
    base.metrics.setdefault("cost_usd", None)
    base.metrics.setdefault("cost_source", None)
    base.metrics.setdefault("time_to_first_token_ms", None)
    base.metrics.setdefault("screenshot_capture_ms", None)
    base.metrics.setdefault("recovery_attempted", False)
    base.metrics.setdefault("recovery_succeeded", None)
    base.metrics.update({"wall_ms": wall_ms, "task_wall_ms": wall_ms, "tool_calls": trace.total_tool_calls,
                         "screenshots_taken": sum(1 for tc in trace.tool_calls if tc.has_screenshot),
                         "pre_screenshot_file": bool(pre_screenshot and pre_screenshot.exists()),
                         "post_screenshot_file": bool(post_screenshot and post_screenshot.exists())})
    recall_outcome = None
    if task.expected_recalled_memory_ids:
        recall_outcome = evaluate_expected_recalled_memory_ids(
            history,
            task.expected_recalled_memory_ids,
            episode=episode,
            recall_tool=task.expected_recalled_memory_tool,
            require_inline_recall=task.expected_recall_from_consolidation,
        )
        base.metrics.update({
            "expected_recalled_memory_ids": recall_outcome.expected_memory_ids,
            "recalled_memory_ids": recall_outcome.recalled_memory_ids,
            "memory_recall_evidence_source": recall_outcome.evidence_source,
            "expected_recalled_memory_match": recall_outcome.passed,
        })
        trace_dict.update({
            "recalled_memory_ids": recall_outcome.recalled_memory_ids,
            "memory_recall_evidence_source": recall_outcome.evidence_source,
            "expected_recalled_memory_match": recall_outcome.passed,
        })
    (artifact_dir / "trace.json").write_text(
        json.dumps(trace_dict, ensure_ascii=False, indent=2), encoding="utf-8")
    outcome = evaluate_hard_assertions(trace, task.hard_assertions, timed_out=timed_out)
    base.hard_assertions = outcome.results
    base.hard_assertion_failures = list(outcome.failures)
    if judge_cfg is None and any(item.scope == "precondition" for item in task.rubric):
        # Reuse ordinary deterministic scoring with visual checks removed, then
        # defer attribution. Persist evaluation errors as well as assertion failures.
        result = evaluate_task_history(
            suite=suite, task=dc.replace(task, rubric=outcome_rubric), history=history,
            attempt=attempt, artifact_dir=artifact_dir, judge_cfg=None, judge_cache_dir=judge_cache_dir,
            run_id=run_id, timed_out=timed_out, metrics=metrics, pre_screenshot=pre_screenshot,
            post_screenshot=post_screenshot, started_at=started, started_mono=started_mono,
            episode=episode, memory_state=memory_state,
            memory_state_error=memory_state_error,
        )
        # Ordinary scoring can stop at an earlier hard gate. Record the remaining
        # answer/recall evidence too so offline judging cannot turn it into success.
        if task.expected_answer is not None:
            answer = evaluate_expected_answer(trace.final_response, task.expected_answer, task.answer_format or "option_letter")
            result.hard_assertions.expected_answer = answer.passed
            result.metrics.update(expected_answer=answer.expected_answer, predicted_answer=answer.predicted_answer,
                                  expected_answer_match=answer.passed)
        if recall_outcome is not None:
            result.hard_assertions.expected_recalled_memory = recall_outcome.passed
        result.metrics["deterministic_outcome"] = {
            "status": result.status,
            "metrics": {k: result.metrics.get(k) for k in
                        ("success", "agent_eligible", "quality_score", "failure_class", "first_failure_stage")},
        }
        if (recall_outcome is not None and recall_outcome.passed is None):
            result.metrics["deterministic_outcome"].update(status="judge_error", metrics={
                "success": None, "agent_eligible": False, "quality_score": None,
                "failure_class": "evaluation", "first_failure_stage": "evaluation"})
        result.rubric_spec = [dc.asdict(r) for r in task.rubric]
        result.status = "skipped"
        result.metrics.update(judging_disabled=True, preconditions_pending=True,
                              error="Precondition and outcome judging disabled; run rejudge to score this attempt.",
                              quality_score=None)
        _set_outcome_metrics(result, success=None, eligible=False, failure_class="skipped", stage="evaluation")
        return result
    preconditions = check_preconditions(task.rubric, pre_screenshot, judge_cfg, judge_cache_dir)
    base.metrics.update(preconditions)
    if preconditions and preconditions["preconditions_passed"] is not True:
        unavailable = preconditions["preconditions_passed"] is None
        base.status = "judge_error" if unavailable else "skipped"
        base.metrics["quality_score"] = None
        if unavailable:
            base.metrics["judge_error"] = preconditions["precondition_error"]
        _set_outcome_metrics(base, success=None, eligible=False,
                             failure_class="evaluation" if unavailable else "environment",
                             stage="evaluation" if unavailable else "setup")
        base.finished_at = now_iso()
        return base
    if task.memory_assertions is not None and not timed_out and not base.metrics.get("agent_error"):
        if memory_state_error or memory_state is None:
            base.status = "judge_error"
            base.metrics["judge_error"] = memory_state_error or "Memory state unavailable"
            _set_outcome_metrics(base, success=None, eligible=False, failure_class="evaluation", stage="evaluation")
            base.finished_at = now_iso()
            return base
        try:
            assert_memory_results(memory_state, task.memory_assertions)
            base.hard_assertions.memory_state = True
        except SetupAssertionError as e:
            base.hard_assertions.memory_state = False
            outcome.all_passed = False
            base.hard_assertion_failures.append(HardAssertionFailure(
                id="memory_state", label="Memory State",
                requirement=json.dumps(task.memory_assertions, ensure_ascii=False), actual=str(e),
            ))
    if recall_outcome is not None:
        base.hard_assertions.expected_recalled_memory = recall_outcome.passed
    execution_error = bool(base.metrics.get("agent_error"))
    # Without episode evidence, required-call matching compared unverified error
    # status and raw (possibly pixel) arguments, so neither its pass nor its
    # failure measures the agent. Other failed assertions still count.
    unverified_required_calls = (
        not episode_evidence_applied
        and outcome.results.required_tool_calls is not None
        and not execution_error
        and not timed_out
        and all(f.id == "required_tool_calls" for f in base.hard_assertion_failures)
    )
    if unverified_required_calls:
        base.status = "judge_error"
        base.metrics["judge_error"] = "Episode tool evidence is unavailable; required tool calls could not be verified."
        base.metrics["quality_score"] = None
        _set_outcome_metrics(base, success=None, eligible=False, failure_class="evaluation", stage="evaluation")
        base.finished_at = now_iso()
        return base
    if events_incomplete and not execution_error and not timed_out:
        missing_evidence_ids = frozenset({"min_tool_calls", "required_tools", "required_tool_calls"})
        definitive_failures = [
            f for f in base.hard_assertion_failures if f.id not in missing_evidence_ids
        ]
        if base.hard_assertions is not None:
            if base.hard_assertions.max_tool_calls is True:
                base.hard_assertions.max_tool_calls = None
            for field_name in ("min_tool_calls", "required_tools", "required_tool_calls"):
                if getattr(base.hard_assertions, field_name) is False:
                    setattr(base.hard_assertions, field_name, None)
        base.hard_assertion_failures = definitive_failures
        if not definitive_failures:
            base.status = "judge_error"
            base.metrics["judge_error"] = (
                "Delegated Worker episode evidence is incomplete; tool-call assertions could not be verified."
            )
            base.metrics["quality_score"] = None
            _set_outcome_metrics(base, success=None, eligible=False, failure_class="evaluation", stage="evaluation")
            base.finished_at = now_iso()
            return base
    if execution_error or not outcome.all_passed:
        base.status = "timeout" if timed_out else "failed"
        execution_started = (
            trace.total_tool_calls > 0
            or bool(trace.final_response)
            or any(message.get("type") == "assistant" and bool(message.get("content", "").strip())
                   for message in history)
            or any(isinstance(base.metrics.get(key), (int, float)) and base.metrics[key] > 0
                   for key in ("output_tokens", "reasoning_tokens"))
        )
        # A request/retry count is not evidence of model execution. Some
        # adapters emit zero-usage assistant records for connection errors,
        # while others emit none. Apply the same evidence rule to both.
        base.metrics["execution_started"] = execution_started
        if (execution_error or timed_out) and not execution_started:
            base.metrics["quality_score"] = None
            _set_outcome_metrics(
                base,
                success=None,
                eligible=False,
                failure_class="unknown",
                stage="unknown",
            )
        else:
            base.metrics["quality_score"] = 0.0
            _set_outcome_metrics(
                base,
                success=False,
                eligible=True,
                failure_class="unknown" if execution_error else "agent",
                stage=_failure_stage(base),
            )
        base.finished_at = now_iso()
        return base
    if task.expected_answer is not None:
        answer_outcome = evaluate_expected_answer(
            trace.final_response, task.expected_answer, task.answer_format or "option_letter"
        )
        base.metrics.update({
            "expected_answer": answer_outcome.expected_answer,
            "predicted_answer": answer_outcome.predicted_answer,
            "expected_answer_match": answer_outcome.passed,
        })
        base.hard_assertions.expected_answer = answer_outcome.passed
        if not answer_outcome.passed:
            base.hard_assertion_failures.append(
                HardAssertionFailure(
                    id="expected_answer",
                    label="Expected Answer",
                    requirement=f"Final answer must be {answer_outcome.expected_answer or 'unparseable expected answer'}.",
                    actual=f"Predicted answer was {answer_outcome.predicted_answer or 'none'}.",
                )
            )
            base.status = "failed"
            base.metrics["quality_score"] = 0.0
            _set_outcome_metrics(base, success=False, eligible=True, failure_class="agent", stage="unknown")
            base.finished_at = now_iso()
            return base
    if recall_outcome is not None:
        if recall_outcome.passed is None:
            base.status = "judge_error"
            base.metrics["judge_error"] = (
                "Memory recall evidence is unavailable: episode could not be used "
                "and inline recall_memory results were incomplete or unparsable."
            )
            base.metrics["quality_score"] = None
            _set_outcome_metrics(base, success=None, eligible=False, failure_class="evaluation", stage="evaluation")
            base.finished_at = now_iso()
            return base
        if recall_outcome.passed is False:
            missing_memory_ids = [
                memory_id
                for memory_id in recall_outcome.expected_memory_ids
                if memory_id not in recall_outcome.recalled_memory_ids
            ]
            if recall_outcome.recall_memory_called:
                actual = (
                    f"Missing: {_format_csv(missing_memory_ids)}. "
                    f"Recalled: {_format_csv(recall_outcome.recalled_memory_ids)}."
                )
            else:
                actual = (
                    "No recall_memory call was found. "
                    f"Missing: {_format_csv(missing_memory_ids)}. Recalled: none."
                )
            base.hard_assertion_failures.append(
                HardAssertionFailure(
                    id="expected_recalled_memory",
                    label="Expected Recalled Memory",
                    requirement=f"Must recall memory id(s): {_format_csv(recall_outcome.expected_memory_ids)}.",
                    actual=actual,
                )
            )
            base.status = "failed"
            base.metrics["quality_score"] = 0.0
            _set_outcome_metrics(base, success=False, eligible=True, failure_class="agent", stage="unknown")
            base.finished_at = now_iso()
            return base
    # Tasks without a rubric are fully decided by their deterministic assertions.
    if not outcome_rubric:
        base.status = "passed"
        base.metrics["quality_score"] = 1.0
        _set_outcome_metrics(base, success=True, eligible=True)
        base.finished_at = now_iso()
        return base
    if judge_cfg is None:
        base.status = "skipped"
        base.metrics["judging_disabled"] = True
        base.metrics["error"] = "Rubric evaluation skipped because judging is disabled; run rejudge to score this attempt."
        base.metrics["quality_score"] = None
        _set_outcome_metrics(base, success=None, eligible=False, failure_class="skipped", stage="evaluation")
        base.metrics["failure_event_ref"] = None
        base.finished_at = now_iso()
        return base
    try:
        verdict = judge_task(
            description=task.description_for_judge,
            task_prompt=base.task_prompt,
            rubric=outcome_rubric,
            pre_screenshot=pre_screenshot if pre_screenshot and pre_screenshot.exists() else None,
            post_screenshot=last_shot_path,
            trace=trace_dict,
            final_response=trace.final_response,
            cfg=judge_cfg,
            cache_dir=judge_cache_dir,
        )
    except Exception as e:
        base.status = "judge_error"
        base.metrics["judge_error"] = str(e)
        base.metrics["quality_score"] = None
        _set_outcome_metrics(base, success=None, eligible=False, failure_class="evaluation", stage="evaluation")
        base.finished_at = now_iso()
        return base
    base.rubric = verdict.verdicts
    base.rubric_pass_count = sum(1 for v in verdict.verdicts if v.verdict == "yes")
    base.metrics["judge_image_count"] = verdict.image_count
    base.metrics["judge_image_labels"] = verdict.image_labels
    (artifact_dir / "judge.json").write_text(json.dumps({
        "verdicts": [dc.asdict(v) for v in verdict.verdicts],
        "overall_notes": verdict.overall_notes,
        "cache_key": verdict.cache_key,
        "image_count": verdict.image_count,
        "image_labels": verdict.image_labels,
    }, ensure_ascii=False, indent=2), encoding="utf-8")
    base.status = "passed" if base.rubric_pass_count == base.rubric_total else "failed"
    base.metrics["quality_score"] = (
        base.rubric_pass_count / base.rubric_total if base.rubric_total else (1.0 if base.status == "passed" else 0.0)
    )
    if base.status == "passed":
        _set_outcome_metrics(base, success=True, eligible=True)
    else:
        _set_outcome_metrics(base, success=False, eligible=True, failure_class="agent", stage="unknown")
    base.finished_at = now_iso()
    return base


def run_one_task(
    client: AgentClient,
    suite: Suite,
    task: TaskSpec,
    attempt: int,
    artifact_dir: Path,
    judge_cfg: JudgeConfig | None,
    judge_cache_dir: Path | None,
    run_id: str,
    environment_url: str | None = None,
    benchmark_task_id: str | None = None,
    after_setup: Callable[[], None] | None = None,
    execution_mode: str = "backend-text",
    fixture_token: str = "",
    setup_timeout_sec: int = DEFAULT_ENVIRONMENT_SETUP_TIMEOUT_SEC,
) -> TaskResult:
    if task.scenario is not None:
        if execution_mode != "realtime-text":
            raise ValueError("scenario tasks require realtime-text")
        if after_setup:
            raise ValueError("scenario tasks do not support device setup callbacks")
        from runner.scenario import execute_scenario
        return execute_scenario(client, suite, task, attempt, artifact_dir, run_id,
                                environment_url or "", judge_cfg, benchmark_task_id, fixture_token,
                                setup_timeout_sec=setup_timeout_sec)
    artifact_dir.mkdir(parents=True, exist_ok=True)
    started = now_iso()
    started_mono = time.monotonic()
    base = TaskResult(
        suite=suite.name, run_id=run_id, task_id=task.id, category=task.category,
        attempt=attempt, status="failed",
        rubric=[], rubric_pass_count=0, rubric_total=sum(item.scope == "outcome" for item in task.rubric),
        artifact_dir=str(artifact_dir), started_at=started,
        task_prompt=f"{suite.prompt_prefix.rstrip()}\n\n{task.prompt}".strip(),
        description_for_judge=task.description_for_judge,
        rubric_spec=[dc.asdict(r) for r in task.rubric],
        metrics=_attempt_metric_defaults(),
    )
    setup_result: dict[str, Any] | None = None
    try:
        setup_started_mono = time.monotonic()
        setup_result = prepare_task_isolation(
            client,
            suite,
            task,
            environment_url=environment_url,
            benchmark_task_id=benchmark_task_id,
            setup_timeout_sec=setup_timeout_sec,
        )
        if after_setup is not None:
            after_setup()
        base.metrics["setup_ms"] = int((time.monotonic() - setup_started_mono) * 1000)
    except SetupAssertionError as e:
        eligible = e.agent_eligible
        evidence = {"error": str(e), "setup_step": getattr(e, "setup_step", None)}
        for field in ("consolidation", "memory_state"):
            value = getattr(e, field, None)
            if value is not None:
                evidence[field] = value
        (artifact_dir / "setup_failure.json").write_text(
            json.dumps(evidence, ensure_ascii=False, indent=2), encoding="utf-8",
        )
        consolidation = evidence.get("consolidation")
        if isinstance(consolidation, dict):
            (artifact_dir / "consolidation.json").write_text(
                json.dumps(consolidation, ensure_ascii=False, indent=2), encoding="utf-8",
            )
        if eligible:
            base.hard_assertion_failures.append(HardAssertionFailure(
                id="setup_evaluation", label="Memory Behavior",
                requirement="The evaluated setup step must satisfy its behavior assertions.",
                actual=str(e),
            ))
        base.status = "failed"
        base.metrics = {
            **_attempt_metric_defaults(),
            "error": f"setup assertion: {e}",
            "success": False,
            "agent_eligible": eligible,
            "failure_class": "agent" if eligible else "environment",
            "quality_score": 0.0 if eligible else None,
            "first_failure_stage": "setup",
            "failure_event_ref": "setup_failure.json",
            "setup_ms": int((time.monotonic() - started_mono) * 1000),
        }
        if isinstance(consolidation, dict):
            assessment = consolidation.get("assessment")
            memory_ids = consolidation.get("memory_ids")
            base.metrics["consolidation_goal_result"] = assessment.get("goal_result") if isinstance(assessment, dict) else None
            base.metrics["consolidation_memory_count"] = len(memory_ids) if isinstance(memory_ids, list) else None
        base.finished_at = now_iso()
        return base
    except (ResetError, AgentTimeoutError, AgentRequestError) as e:
        failed_consolidation = getattr(e, "consolidation", None)
        if isinstance(failed_consolidation, dict):
            (artifact_dir / "consolidation.json").write_text(
                json.dumps(failed_consolidation, ensure_ascii=False, indent=2),
                encoding="utf-8",
            )
        base.status = "failed" if isinstance(failed_consolidation, dict) else "skipped"
        base.metrics = {
            **_attempt_metric_defaults(),
            "error": f"setup: {e}",
            "success": False if isinstance(failed_consolidation, dict) else None,
            "agent_eligible": False,
            "failure_class": "environment" if isinstance(failed_consolidation, dict) else "skipped",
            "first_failure_stage": "setup",
            "setup_ms": int((time.monotonic() - started_mono) * 1000),
        }
        if isinstance(failed_consolidation, dict):
            base.metrics["consolidation_goal_result"] = (
                failed_consolidation.get("assessment", {}).get("goal_result")
                if isinstance(failed_consolidation.get("assessment"), dict)
                else None
            )
            base.metrics["consolidation_memory_count"] = len(
                failed_consolidation.get("memory_ids", [])
            )
        base.finished_at = now_iso()
        return base
    if setup_result is not None:
        if setup_result.get("mobilegym_commit"):
            base.metrics["mobilegym_commit"] = setup_result["mobilegym_commit"]
        if setup_result.get("consolidation") is not None:
            (artifact_dir / "consolidation.json").write_text(
                json.dumps(setup_result["consolidation"], ensure_ascii=False, indent=2),
                encoding="utf-8",
            )
            consolidation = setup_result["consolidation"]
            base.metrics["consolidation_goal_result"] = (
                consolidation.get("assessment", {}).get("goal_result")
                if isinstance(consolidation.get("assessment"), dict)
                else None
            )
            base.metrics["consolidation_memory_count"] = len(
                consolidation.get("memory_ids", [])
            )
        else:
            (artifact_dir / "setup.json").write_text(
                json.dumps(setup_result, ensure_ascii=False, indent=2),
                encoding="utf-8",
            )
            if "device_prepare" in setup_result:
                base.metrics["setup_path"] = "device_prepare"
            elif "device_prepare_fallback" in setup_result:
                base.metrics["setup_path"] = "agent_fallback"
    effective_task = task
    if task.expected_recall_from_consolidation:
        consolidation = None
        if isinstance(setup_result, dict):
            by_type = setup_result.get("consolidations_by_type")
            if isinstance(by_type, dict):
                preferred_type = (
                    "seed_episode"
                    if task.expected_recalled_memory_tool == "recall_device_memory"
                    else "seed_notification"
                )
                consolidation = by_type.get(preferred_type)
            if consolidation is None:
                consolidation = setup_result.get("consolidation")
        memory_ids = consolidation.get("memory_ids") if isinstance(consolidation, dict) else None
        if not isinstance(memory_ids, list) or not memory_ids:
            base.status = "failed"
            base.metrics["error"] = "expected_recall_from_consolidation requires non-empty consolidation memory_ids"
            _set_outcome_metrics(base, success=False, eligible=False, failure_class="environment", stage="setup")
            base.finished_at = now_iso()
            return base
        effective_task = dc.replace(task, expected_recalled_memory_ids=[str(item) for item in memory_ids])
    pre_path = artifact_dir / "pre.jpg"
    attachments = None
    input_screenshot_path = (
        suite.source_path.parent / task.input_screenshot
        if task.input_screenshot
        else None
    )
    if input_screenshot_path is not None and not input_screenshot_path.exists():
        base.status = "skipped"
        base.metrics = {
            **_attempt_metric_defaults(),
            "error": f"input_screenshot not found: {input_screenshot_path}",
            "success": None,
            "agent_eligible": False,
            "failure_class": "skipped",
            "first_failure_stage": "setup",
        }
        base.finished_at = now_iso()
        return base
    mock_environment = effective_mock_environment(suite, task)
    uses_single_frame_mock = bool(
        mock_environment is not None and mock_environment.single_frame
    )
    if uses_single_frame_mock:
        if environment_url:
            try:
                capture_started = time.monotonic()
                take_environment_screenshot(
                    environment_url,
                    pre_path,
                    benchmark_task_id=benchmark_task_id,
                )
                base.metrics["screenshot_capture_ms"] = (base.metrics.get("screenshot_capture_ms") or 0) + int((time.monotonic() - capture_started) * 1000)
                base.metrics["screenshot_capture_source"] = "environment_bridge"
            except Exception as e:
                base.metrics["pre_screenshot_error"] = str(e)[:300]
        else:
            base.metrics["pre_screenshot_error"] = (
                "environment_url is required for mock screenshot capture"
            )
        if not pre_path.exists() and input_screenshot_path is not None:
            shutil.copy(input_screenshot_path, pre_path)
    elif input_screenshot_path is not None:
        shutil.copy(input_screenshot_path, pre_path)
        img_b64 = base64.b64encode(input_screenshot_path.read_bytes()).decode("ascii")
        with Image.open(input_screenshot_path) as image:
            width, height = image.size
        attachments = [
            {
                "kind": "image",
                "mime_type": "image/jpeg",
                "width": width,
                "height": height,
                "data": img_b64,
            }
        ]
    else:
        if environment_url:
            try:
                capture_started = time.monotonic()
                take_environment_screenshot(
                    environment_url,
                    pre_path,
                    benchmark_task_id=benchmark_task_id,
                )
                base.metrics["screenshot_capture_ms"] = (base.metrics.get("screenshot_capture_ms") or 0) + int((time.monotonic() - capture_started) * 1000)
                base.metrics["screenshot_capture_source"] = "environment_bridge"
            except Exception as e:
                base.metrics["pre_screenshot_error"] = str(e)[:300]
    timed_out = False
    episode = None
    episode_id = None
    delegated_task_ids: list[str] = []
    delegated_task_details: list[dict[str, Any]] = []
    delegated_worker_episodes: list[dict[str, Any]] = []
    fg_history: list[dict[str, Any]] | None = None
    base.metrics.setdefault("recovery_attempted", False)
    base.metrics.setdefault("recovery_succeeded", None)
    task_started_mono = time.monotonic()
    try:
        prompt = effective_task.prompt
        if suite.prompt_prefix:
            prompt = f"{suite.prompt_prefix.rstrip()}\n\n{effective_task.prompt}"
        chat_kwargs: dict[str, Any] = {
            "timeout_sec": task.hard_assertions.must_complete_within_sec,
            "attachments": attachments,
        }
        if effective_task.execution_target == "worker":
            base.metrics["execution_target"] = "worker"
            chat = client.worker_chat(prompt, **chat_kwargs)
        else:
            chat = client.chat(prompt, **chat_kwargs)
        fg_history = chat.history
        history = chat.history
        # The client resolves request-scoped evidence. Context history may refer
        # to an earlier task, so never replace a missing request ID with it.
        episode_id = chat.episode_id
        # Wait for history-visible Workers BEFORE fetching the foreground
        # episode so foreground episode I/O never consumes Worker budget.
        if effective_task.execution_target != "worker":
            delegated_task_ids = created_agent_task_ids(chat.history)
        if delegated_task_ids:
            remaining_sec = task.hard_assertions.must_complete_within_sec - (
                time.monotonic() - task_started_mono
            )
            delegated_task_details = client.wait_for_agent_tasks(
                delegated_task_ids,
                timeout_sec=max(0.0, remaining_sec),
            )
            _record_delegated_task_error(delegated_task_details, base.metrics)
        base.metrics["task_wall_ms"] = int((time.monotonic() - task_started_mono) * 1000)
    except AgentTimeoutError as exc:
        base.metrics["task_wall_ms"] = int((time.monotonic() - task_started_mono) * 1000)
        timed_out = True
        if fg_history is not None:
            history = fg_history
            delegated_task_details = list(getattr(exc, "task_snapshots", None) or [])
        else:
            history = client_history_or_empty(client)
            episode_id = _request_episode_id(client, exc)
            if effective_task.execution_target != "worker":
                delegated_task_ids = _request_delegated_task_ids(
                    client,
                    exc,
                    history,
                    episode_id=episode_id,
                )
                pending_tasks = getattr(client, "_pending_agent_task_ids", None)
                if delegated_task_ids and isinstance(pending_tasks, set):
                    pending_tasks.update(delegated_task_ids)
        base.metrics["recovery_attempted"] = True
        recovery_succeeded = recover_agent_after_timeout(client)
        base.metrics["recovery_succeeded"] = recovery_succeeded
        if not recovery_succeeded:
            base.metrics["recovery_failed"] = True
    except Exception as e:
        base.metrics["task_wall_ms"] = int((time.monotonic() - task_started_mono) * 1000)
        if fg_history is not None:
            history = fg_history
            delegated_task_details = list(getattr(e, "task_snapshots", None) or [])
        else:
            history = client_history_or_empty(client)
            episode_id = _request_episode_id(client, e)
            if effective_task.execution_target != "worker":
                delegated_task_ids = _request_delegated_task_ids(
                    client,
                    e,
                    history,
                    episode_id=episode_id,
                )
                pending_tasks = getattr(client, "_pending_agent_task_ids", None)
                if delegated_task_ids and isinstance(pending_tasks, set):
                    pending_tasks.update(delegated_task_ids)
        base.metrics["agent_error"] = str(e)[:300]
        # Recover accepted chats or delegated Workers before capturing post-state
        # so an active Worker cannot continue mutating device state.
        has_pending_work = bool(
            getattr(client, "_pending_chat_request_ids", None)
            or getattr(client, "_pending_agent_task_ids", None)
        )
        if has_pending_work:
            base.metrics["recovery_attempted"] = True
            recovery_succeeded = recover_agent_after_timeout(client)
            base.metrics["recovery_succeeded"] = recovery_succeeded
            if not recovery_succeeded:
                base.metrics["recovery_failed"] = True
    if episode_id is not None:
        base.metrics["episode_id"] = episode_id
        max_attempts = (
            2
            if not timed_out
            and not base.metrics.get("agent_error")
            and effective_task.execution_target != "worker"
            else 1
        )
        for attempt_idx in range(max_attempts):
            try:
                episode = client.get_episode(episode_id)
                base.metrics.pop("episode_error", None)
                break
            except (AgentTimeoutError, AgentRequestError) as e:
                base.metrics["episode_error"] = str(e)[:300]
                if attempt_idx + 1 >= max_attempts:
                    break
                remaining_sec = task.hard_assertions.must_complete_within_sec - (
                    time.monotonic() - task_started_mono
                )
                if remaining_sec <= 0:
                    break
            except Exception as e:
                base.metrics["episode_error"] = str(e)[:300]
                break
    if effective_task.execution_target != "worker" and episode is not None:
        new_episode_task_ids = [
            tid
            for tid in created_agent_task_ids(episode_tool_messages(episode))
            if tid not in delegated_task_ids
        ]
        if new_episode_task_ids:
            delegated_task_ids.extend(new_episode_task_ids)
            if not timed_out and not base.metrics.get("agent_error"):
                remaining_sec = task.hard_assertions.must_complete_within_sec - (
                    time.monotonic() - task_started_mono
                )
                try:
                    extra_details = client.wait_for_agent_tasks(
                        new_episode_task_ids,
                        timeout_sec=max(0.0, remaining_sec),
                    )
                    delegated_task_details.extend(extra_details)
                    _record_delegated_task_error(extra_details, base.metrics)
                except AgentTimeoutError as exc:
                    timed_out = True
                    delegated_task_details.extend(list(getattr(exc, "task_snapshots", None) or []))
                    base.metrics["recovery_attempted"] = True
                    recovery_succeeded = recover_agent_after_timeout(client)
                    base.metrics["recovery_succeeded"] = recovery_succeeded
                    if not recovery_succeeded:
                        base.metrics["recovery_failed"] = True
                except Exception as exc:
                    delegated_task_details.extend(list(getattr(exc, "task_snapshots", None) or []))
                    base.metrics["agent_error"] = str(exc)[:300]
                    has_pending_work = bool(
                        getattr(client, "_pending_chat_request_ids", None)
                        or getattr(client, "_pending_agent_task_ids", None)
                    )
                    if has_pending_work:
                        base.metrics["recovery_attempted"] = True
                        recovery_succeeded = recover_agent_after_timeout(client)
                        base.metrics["recovery_succeeded"] = recovery_succeeded
                        if not recovery_succeeded:
                            base.metrics["recovery_failed"] = True
                base.metrics["task_wall_ms"] = int((time.monotonic() - task_started_mono) * 1000)
    if delegated_task_ids:
        wait_sec = 1.0 if timed_out else 3.0
        incomplete_task_ids: set[str] = set()
        for tid in delegated_task_ids:
            try:
                delegated_worker_episodes.extend(
                    client.fetch_task_episodes(tid, wait_sec=wait_sec)
                )
                if tid in getattr(client, "_incomplete_episode_task_ids", set()):
                    incomplete_task_ids.add(tid)
            except Exception as e:
                incomplete_task_ids.add(tid)
                base.metrics.setdefault("episode_error", str(e)[:300])
        base.metrics["delegated_task_ids"] = list(delegated_task_ids)
        worker_ep_ids = [
            str(ep.get("id") or "").strip()
            for ep in delegated_worker_episodes
            if isinstance(ep, dict) and str(ep.get("id") or "").strip()
        ]
        if worker_ep_ids:
            base.metrics["delegated_episode_ids"] = worker_ep_ids
        if delegated_task_details:
            (artifact_dir / "agent_tasks.json").write_text(
                json.dumps(delegated_task_details, ensure_ascii=False, indent=2),
                encoding="utf-8",
            )
        all_episodes = [ep for ep in (episode, *delegated_worker_episodes) if ep is not None]
        if all_episodes:
            (artifact_dir / "episodes.json").write_text(
                json.dumps(all_episodes, ensure_ascii=False, indent=2),
                encoding="utf-8",
            )
        fg_reconstructed = tool_execution_history(history, episode)
        history = merge_delegated_history(fg_reconstructed, delegated_task_details, delegated_worker_episodes)
        episode = merge_delegated_episode(
            episode,
            delegated_task_details,
            delegated_worker_episodes,
            expected_task_ids=delegated_task_ids,
            incomplete_task_ids=incomplete_task_ids,
        )
    # Capture the final device state directly from the environment screen API.
    # The agent history no longer embeds base64 image data, so the post-screenshot
    # must be grabbed live rather than extracted from history.
    post_path = artifact_dir / "post.jpg"
    if uses_single_frame_mock:
        post_path = None
    elif environment_url:
        try:
            capture_started = time.monotonic()
            take_environment_screenshot(
                environment_url,
                post_path,
                benchmark_task_id=benchmark_task_id,
            )
            base.metrics["screenshot_capture_ms"] = (base.metrics.get("screenshot_capture_ms") or 0) + int((time.monotonic() - capture_started) * 1000)
            base.metrics["screenshot_capture_source"] = "environment_bridge"
        except Exception as e:
            base.metrics["post_screenshot_error"] = str(e)[:300]
            post_path = None
    else:
        post_path = None
    environment_state: dict[str, Any] | None = None
    environment_state_error = ""
    if effective_task.environment_assertions:
        if not environment_url:
            environment_state_error = "environment_url is required for environment_assertions"
        else:
            try:
                environment_state = read_environment_state(
                    environment_url,
                    benchmark_task_id=benchmark_task_id,
                )
                (artifact_dir / "environment_state.json").write_text(
                    json.dumps(environment_state, ensure_ascii=False, indent=2),
                    encoding="utf-8",
                )
            except Exception as exc:
                environment_state_error = str(exc)[:300]

    memory_state = None
    memory_state_error = ""
    if effective_task.memory_assertions is not None and not timed_out and not base.metrics.get("agent_error"):
        try:
            memory_state = read_memory_results(client, effective_task.memory_assertions)
        except (ResetError, AgentTimeoutError, AgentRequestError) as e:
            memory_state_error = str(e)

    result = evaluate_task_history(
        suite=suite,
        task=effective_task,
        history=history,
        attempt=attempt,
        artifact_dir=artifact_dir,
        judge_cfg=judge_cfg,
        judge_cache_dir=judge_cache_dir,
        run_id=run_id,
        timed_out=timed_out,
        metrics=base.metrics,
        pre_screenshot=pre_path if pre_path.exists() else None,
        post_screenshot=post_path if post_path and post_path.exists() else None,
        started_at=started,
        started_mono=None,
        episode=episode,
        memory_state=memory_state,
        memory_state_error=memory_state_error,
    )
    return _apply_environment_assertions(
        result,
        effective_task,
        environment_state,
        environment_state_error,
    )


def _apply_environment_assertions(
    result: TaskResult,
    task: TaskSpec,
    state: dict[str, Any] | None,
    error: str,
) -> TaskResult:
    if not task.environment_assertions:
        return result
    if result.hard_assertions is None:
        result.hard_assertions = HardAssertionResults()
    if error or state is None:
        result.hard_assertions.environment_state = None
        result.metrics["environment_state_error"] = error or "environment state unavailable"
        result.status = "judge_error"
        result.metrics["quality_score"] = None
        _set_outcome_metrics(
            result,
            success=None,
            eligible=False,
            failure_class="evaluation",
            stage="evaluation",
        )
        result.finished_at = now_iso()
        return result

    checks = evaluate_environment_state_assertions(state, task.environment_assertions)
    result.metrics["environment_state_assertions"] = [dc.asdict(check) for check in checks]
    all_passed = all(check.passed for check in checks)
    result.hard_assertions.environment_state = all_passed
    if not all_passed:
        for check in checks:
            if check.passed:
                continue
            result.hard_assertion_failures.append(
                HardAssertionFailure(
                    id=f"environment_state:{check.path}",
                    label="Environment State",
                    requirement=f"{check.path} must equal {check.expected!r}.",
                    actual=f"Observed {check.actual!r}.",
                )
            )
        if result.status == "passed" or (
            result.status == "skipped"
            and result.metrics.get("judging_disabled")
            and not result.metrics.get("preconditions_pending")
        ):
            if result.metrics.pop("judging_disabled", False):
                result.metrics.pop("error", None)
                result.metrics["first_failure_stage"] = "unknown"
            result.status = "failed"
            result.metrics["quality_score"] = 0.0
            _set_outcome_metrics(
                result,
                success=False,
                eligible=True,
                failure_class="agent",
                stage=_failure_stage(result),
            )
    result.finished_at = now_iso()
    return result


def client_history_or_empty(client: AgentClient) -> list[dict]:
    try:
        return client.get_history()
    except Exception:
        pass
    return []


def _format_csv(items: list[str]) -> str:
    return ", ".join(items) if items else "none"


def _record_delegated_task_error(
    task_details: list[dict[str, Any]],
    metrics: dict[str, Any],
) -> None:
    if metrics.get("agent_error"):
        return
    for detail in task_details:
        task_obj = detail.get("task") if isinstance(detail, dict) else None
        if not isinstance(task_obj, dict):
            continue
        status = str(task_obj.get("status") or "").strip().lower()
        if status in {"failed", "cancelled"}:
            tid = str(task_obj.get("id") or "").strip()
            err_msg = str(task_obj.get("error") or status).strip()
            metrics["agent_error"] = f"delegated task {tid} {status}: {err_msg}"[:300]
            return


def _request_delegated_task_ids(
    client: AgentClient,
    error: Exception,
    history: list[dict[str, Any]],
    *,
    episode_id: str | None = None,
) -> list[str]:
    """Extract create_agent_task IDs scoped to the timed-out or failed request."""
    req_id = str(getattr(error, "request_id", None) or "").strip()
    if req_id and hasattr(client, "chat_result_messages"):
        try:
            req_messages = client.chat_result_messages(req_id)
        except Exception:
            req_messages = []
        if req_messages:
            return created_agent_task_ids(req_messages)
    ep_id = str(episode_id or "").strip()
    scoped: list[dict[str, Any]] = []
    for msg in history:
        if not isinstance(msg, dict):
            continue
        msg_req = str(msg.get("request_id") or "").strip()
        msg_ep = str(msg.get("episode_id") or "").strip()
        if req_id and msg_req:
            if msg_req != req_id:
                continue
        elif ep_id and msg_ep:
            if msg_ep != ep_id:
                continue
        elif (req_id or ep_id) and (msg_req or msg_ep):
            continue
        scoped.append(msg)
    return created_agent_task_ids(scoped)


def _request_episode_id(client: AgentClient, error: Exception) -> str | None:
    episode_id = getattr(error, "episode_id", None)
    if episode_id:
        return episode_id
    request_id = getattr(error, "request_id", None)
    if request_id:
        try:
            return client.chat_episode_id(request_id)
        except Exception:
            # Correlation must not replace the original execution failure.
            pass
    return None
