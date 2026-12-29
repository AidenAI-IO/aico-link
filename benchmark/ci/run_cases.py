"""Run several catalogued benchmark CI cases concurrently inside one job.

A matrix job per case pays the checkout, uv sync and Docker preflight cost once
per case and, with a single runner serving the label, still runs them one at a
time. Fanning out here collapses that setup to once per job and overlaps the
cases that are genuinely independent: run directories, container names and
published ports are all keyed by run id.

Container-backed cases share a bounded pool of slots. Each ADB task leases
one device from a separate pool shared across suite processes.
External hardware cannot be shared, so those cases run one at a time.
"""

from __future__ import annotations

import argparse
import collections
import concurrent.futures
import dataclasses as dc
import ipaddress
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import ExitStack, nullcontext
from pathlib import Path
from typing import Any, Collection, Mapping

from ci.plan import (
    BENCHMARK_ROOT,
    HARDWARE_ENVIRONMENTS,
    CatalogError,
    SuiteCase,
    _suite_tasks,
)
from ci.prepare_images import mobilegym_capacity
from ci.publish_langfuse import DEFAULT_RUN_TIMEOUT_SEC, publish_run
from ci.run_case import (
    MOBILEGYM_VERSION_MIXED, SharedPhones, SharedPhoneSetupError, _incomplete_run_reasons,
    mixed_mobilegym_run, run_case,
)
from runner.adb_pool import AndroidPool, android_serials, prepare_bridge_device
from runner.agent_slot import ISOLATED_SLOTS_ENV, POOL_ENV, START_DIR_ENV, SUBNETS_ENV, agent_pool
from runner.android_phone_bridge import BridgeStartupError
from runner.environment import mobilegym_bridge_bind_host
from runner.worker_slots import claim_slot

DEFAULT_MAX_PARALLEL = 2
MAX_ISOLATED_SLOTS = 16
LOG_TAIL_LINES = 40
# Set to "0" by the workflow when the shared Aico App install failed.
AIDENBRIDGE_READY_ENV = "AIDENBRIDGE_READY"


@dc.dataclass(frozen=True)
class CaseOutcome:
    case_id: str
    run_id: str
    returncode: int
    duration_seconds: float
    log_path: Path
    error_summary: str = ""
    retry_reason: str = ""

    @property
    def ok(self) -> bool:
        return self.returncode == 0


def _cases_from_matrix(matrix_json: str) -> tuple[SuiteCase, ...]:
    try:
        payload = json.loads(matrix_json)
    except json.JSONDecodeError as exc:
        raise CatalogError(f"matrix JSON is not valid: {exc}") from exc
    if not isinstance(payload, dict):
        raise CatalogError("matrix JSON must be an object")
    entries = payload.get("include")
    if not isinstance(entries, list) or not entries:
        raise CatalogError("matrix JSON has no include entries")
    cases: list[SuiteCase] = []
    for index, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise CatalogError(f"matrix entry {index} must be an object")
        try:
            cases.append(SuiteCase(**entry))
        except TypeError as exc:
            raise CatalogError(f"invalid matrix entry {index}: {exc}") from exc
    return tuple(cases)


def _log_tail(log_path: Path, lines: int = LOG_TAIL_LINES) -> str:
    try:
        content = log_path.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return ""
    tail = content.splitlines()[-lines:]
    return "\n".join(tail)


def _record_setup_failure(
    case: SuiteCase, run_id: str, environment: Mapping[str, str], error: str,
) -> Path:
    """Keep a planned case visible using the normal, publishable run artifacts."""
    from runner.main import (
        _build_task_units, _planned_metrics_k, _planned_task_attempts,
        _result_totals, _write_suite_snapshot,
    )
    from runner.html_report import generate_report_html
    from runner.judge import JUDGE_PROMPT_VERSION, JudgeConfig
    from runner.report import git_sha, now_iso, write_jsonl, write_manifest, write_metrics, write_summary
    from runner.runtask import skipped_task_result
    from runner.suite import load_suite
    from ci.run_case import _runtime_environment

    runtime = _runtime_environment(environment)
    suite = load_suite(BENCHMARK_ROOT / case.suite)
    if case.task_ids:
        by_id = {task.id: task for task in suite.tasks}
        suite.tasks = [by_id[task_id] for task_id in case.task_ids]
    repeats = runtime.get("BENCHMARK_REPEATS", "").strip()
    repeat_count = int(repeats) if repeats else None
    if repeat_count is not None and repeat_count <= 0:
        raise ValueError("BENCHMARK_REPEATS must be a positive integer")
    units = _build_task_units(argparse.Namespace(repeats=repeat_count), suite, case.target_platform)
    run_dir = BENCHMARK_ROOT / "runs" / run_id
    # Match the normal runner's refusal to overwrite an existing measurement.
    run_dir.mkdir(parents=True, exist_ok=False)
    results = []
    for unit in units:
        result = skipped_task_result(
            suite, unit.task, unit.attempt,
            run_dir / "tasks" / unit.task.id / f"attempt_{unit.attempt}", run_id, error,
        )
        result.metrics["failure_class"] = "environment"
        results.append(result)
    sha, dirty = git_sha(BENCHMARK_ROOT.parent)
    judge = JudgeConfig()
    manifest = {
        "run_id": run_id, "git_sha": sha, "git_dirty": dirty,
        "git_branch": runtime.get("GITHUB_REF_NAME"),
        "suite_path": str(suite.source_path), "suite_sha256": suite.sha256,
        "suite_snapshot_path": _write_suite_snapshot(run_dir, suite),
        "selected_task_ids": case.task_ids,
        "target_platform": case.target_platform,
        "execution_environment": "adb_aidenbridge" if case.android_phone_bridge else case.environment,
        "agent_model": runtime.get("AICO_BENCHMARK_AGENT_MODEL"),
        "judge_config": {"provider": judge.provider,
                         "model": runtime.get("AICO_BENCHMARK_JUDGE_MODEL", judge.model),
                         "base_url": runtime.get("AICO_BENCHMARK_JUDGE_BASE_URL", judge.base_url)},
        "judge_prompt_version": JUDGE_PROMPT_VERSION,
        "started_at": now_iso(), "finished_at": now_iso(),
        "totals": _result_totals(results), "metrics_schema_version": "p0-v1",
        "metrics_k": _planned_metrics_k(units),
        "planned_task_attempts": _planned_task_attempts(units),
    }
    write_manifest(run_dir / "manifest.json", manifest)
    write_jsonl(run_dir / "results.jsonl", results)
    write_metrics(run_dir / "metrics.json", suite.name, manifest, results)
    write_summary(run_dir / "summary.md", suite.name, manifest, results)
    (run_dir / "report.html").write_text(generate_report_html(run_dir), encoding="utf-8")
    log_path = run_dir / "ci-case.log"
    log_path.write_text(error + "\n", encoding="utf-8")
    return log_path


def _archive_mixed_run(run_dir: Path, attempt: int) -> Path:
    """Keep each rejected attempt outside the prefix used for publication."""
    from runner.services import _service_id

    rejected = run_dir.with_name(f"mixed-{run_dir.name}-{attempt}")
    run_dir.rename(rejected)
    # The bridge appends to the same log on retry. Move the closed log first.
    service_dir = run_dir.parent / "cli-services" / _service_id("mobilegym", run_dir.name)
    bridge_log = service_dir / "mobilegym-env.log"
    if bridge_log.is_file():
        bridge_log.replace(rejected / bridge_log.name)
    return rejected


def _planned_attempts(case: SuiteCase, repeats: str) -> int | None:
    """Estimate work from the selected tasks. Leave invalid inputs to the runner."""
    try:
        tasks = _suite_tasks(BENCHMARK_ROOT / "suites", case)
        attempts = 0
        for task_id in case.task_ids or tasks:
            task = tasks[task_id]
            platforms = task.get("platforms")
            bridges = task.get("environment_bridge_types")
            if platforms and case.target_platform != "auto" and case.target_platform not in platforms:
                continue
            if bridges and case.environment == "mobilegym" and "mobilegym" not in bridges:
                continue
            attempts += max(1, int(repeats or task.get("repeats", 1)))
        return attempts
    except (ValueError, KeyError, TypeError, OverflowError):
        return None


def _case_queue(cases: list[SuiteCase], repeats: str, pool_size: int = 0) -> collections.deque[SuiteCase]:
    """Rank pooled cases by demand and standalone isolated cases by sequential batches."""
    planned = []
    for case in cases:
        attempts = _planned_attempts(case, repeats)
        if attempts is not None:
            # Even an entirely skipped suite needs a worker to record results.
            case = dc.replace(case, max_concurrency=min(pool_size or case.max_concurrency, max(1, attempts)))
        work = attempts or 0
        if case.environment == "isolated" and not pool_size:
            work = (work + case.max_concurrency - 1) // case.max_concurrency
        planned.append((work, case))
    planned.sort(key=lambda item: -item[0])
    return collections.deque(case for _, case in planned)


def _first_container_wave(
    phones: collections.deque[SuiteCase],
    isolated: collections.deque[SuiteCase],
    *,
    workers: int,
    capacity: int,
    isolated_slots: int,
    reserved: int,
) -> list[SuiteCase]:
    """Choose the container cases that start immediately, consuming their queues.

    Phone cases lead the wave. It leaves a worker for isolated cases only when
    phone demand reaches capacity and fewer than workers have started. When
    isolated slots depend on the retained phone networks, wait for the phone
    cases so their release can admit isolated work.
    """
    if not (capacity and isolated and (not isolated_slots or reserved < isolated_slots)):
        return []
    wave: list[SuiteCase] = []
    demand = 0
    while phones and len(wave) < workers and (len(wave) < workers - 1 or demand < capacity):
        case = phones.popleft()
        demand += case.max_concurrency
        wave.append(case)
    while isolated and len(wave) < workers:
        wave.append(isolated.popleft())
    return wave


def _next_container_case_index(
    pending: list[SuiteCase],
    running: Collection[SuiteCase],
    *,
    reuse: bool,
    capacity: int,
    agent_limit: int,
) -> int | None:
    """Return the first pending container case allowed to start right now."""
    if not pending:
        return None
    if reuse:
        # Task leases enforce both pool budgets under reuse.
        return 0
    phones = sum(case.max_concurrency for case in running if case.environment == "mobilegym")
    used = sum(case.max_concurrency for case in running if case.environment == "isolated")
    available = agent_limit - used - min(capacity, phones)
    for index, case in enumerate(pending):
        required = case.max_concurrency
        if case.environment == "mobilegym":
            required = min(required, max(0, capacity - phones))
        if required <= available:
            return index
    return None


def _phone_subnets(cidr: str, count: int) -> list[str]:
    """Use the runner's reserved range only when it can cover the entire pool."""
    if not cidr or not count:
        return []
    network = ipaddress.IPv4Network(cidr)
    if network.prefixlen != 24 or not network.subnet_of(ipaddress.IPv4Network("10.0.0.0/8")):
        raise ValueError("expected a reserved /24 in 10.0.0.0/8")
    routes = json.loads(subprocess.check_output(["ip", "-j", "-4", "route", "show", "table", "all"], text=True))
    used = [ipaddress.IPv4Network(route["dst"], strict=False)
            for route in routes if route.get("dst") not in (None, "default", "0.0.0.0/0")]
    ids = subprocess.check_output(["docker", "network", "ls", "-q"], text=True).split()
    if ids:
        pools = subprocess.check_output(
            ["docker", "network", "inspect", "--format", "{{json .IPAM.Config}}", *ids], text=True,
        )
        for line in pools.splitlines():
            for config in json.loads(line) or []:
                subnet = config.get("Subnet")
                if subnet and ":" not in subnet:
                    used.append(ipaddress.IPv4Network(subnet, strict=False))
    if any(network.overlaps(route) for route in used):
        raise ValueError(f"{network} overlaps a route or Docker network")
    slots = list(network.subnets(new_prefix=29))
    if len(slots) < count:
        raise ValueError(f"{network} has too few phone subnets for {count} slots")
    return [str(slot) for slot in slots[:count]]


def run_cases(
    cases: tuple[SuiteCase, ...],
    *,
    run_id_prefix: str,
    environment: Mapping[str, str],
    max_parallel: int = DEFAULT_MAX_PARALLEL,
    max_agents: int | None = None,
    publish_max_parallel: int = 0,
    publish_run_timeout_sec: float = DEFAULT_RUN_TIMEOUT_SEC,
) -> list[CaseOutcome]:
    """Run the cases; with ``publish_max_parallel`` > 0 also publish each run to
    Langfuse as soon as its case finishes, while later cases are still running."""
    # Shared phones and Macs cannot serve two cases at once. ADB cases lease
    # emulators from the pool instead; container-backed ones touch neither.
    external_lock = threading.Lock()
    devices = android_serials(environment)
    # A service may have fewer phones than this job can run in parallel.
    # The bridge can lease fewer than this upper bound if other jobs are active.
    phone_cases = [case for case in cases if case.environment == "mobilegym"]
    capacity = 0
    if phone_cases:
        try:
            prepared = environment.get("BENCHMARK_MOBILEGYM_CAPACITY")
            capacity = int(prepared) if prepared else mobilegym_capacity(
                environment.get("MOBILEGYM_PHONE_API_URL", ""),
                environment.get("MOBILEGYM_API_KEY", ""),
            )
            if capacity < 1:
                raise ValueError("MobileGym capacity must be positive")
        except ValueError as exc:
            print(f"::warning title=MobileGym setup::{exc}", flush=True)
            capacity = 0
    print_lock = threading.Lock()
    started = time.monotonic()

    def emit(message: str) -> None:
        with print_lock:
            elapsed = time.monotonic() - started
            print(f"[{elapsed:7.1f}s] {message}", flush=True)

    def setup_failed(case: SuiteCase, run_id: str, summary: str) -> CaseOutcome:
        # Retain invalid setup attempts without attributing them to the Agent.
        log_path = BENCHMARK_ROOT / "runs" / run_id / "ci-case.log"
        try:
            log_path = _record_setup_failure(case, run_id, environment, summary)
        except Exception as exc:
            # Reporting errors must not prevent independent cases from running.
            summary += ", setup_report_failed"
            emit(f"ERROR   {case.id}: could not record setup failure: {exc}")
        with print_lock:
            print(f"::error title=Benchmark case {case.id}::{summary}", flush=True)
        emit(f"SKIP    {case.id}: {summary}")
        return CaseOutcome(case.id, run_id, 2, 0.0, log_path, summary)

    device_cases = [case for case in cases if case.environment in HARDWARE_ENVIRONMENTS]
    isolated = [case for case in cases if case.environment == "isolated"]
    reuse = environment.get("BENCHMARK_CI_REUSE_AGENTS") == "1"
    adb_count = len(devices) if any(case.environment == "adb" for case in device_cases) else 0
    subnets = []
    if reuse and environment.get("BENCHMARK_CI_PHONE_SUBNET"):
        try:
            subnets = _phone_subnets(environment["BENCHMARK_CI_PHONE_SUBNET"], adb_count + capacity)
        except (OSError, ValueError, subprocess.SubprocessError) as exc:
            emit(f"WARN    Cannot reserve phone networks ({exc}), using Docker automatic pools")
    # --max-agents budgets automatically allocated bridges. Only phones with
    # an explicit, checked subnet can bypass that budget.
    agent_limit = capacity + (MAX_ISOLATED_SLOTS if reuse else sum(c.max_concurrency for c in isolated))
    if max_agents is not None:
        hardware = 0 if subnets else adb_count
        hardware += max((case.max_concurrency for case in device_cases
                         if case.environment == "external"), default=0)
        agent_limit = max_agents - hardware
        if agent_limit < 0 or (not agent_limit and (isolated or (phone_cases and not subnets))):
            raise CatalogError(f"Insufficient Agent networks: {max_agents} available, {hardware} reserved for hardware")
        emit(f"agent budget: {agent_limit} automatic networks for container cases, "
             f"{hardware} for hardware, {len(subnets)} dedicated phone networks")
    repeats = environment.get("BENCHMARK_REPEATS", "").strip()
    adb_environment = dict(environment)
    phone_environment = dict(environment)
    isolated_environment = dict(environment)
    adb_environment[SUBNETS_ENV] = " ".join(subnets[:adb_count])
    phone_environment[SUBNETS_ENV] = " ".join(subnets[adb_count:])
    case_environments = {"adb": adb_environment, "mobilegym": phone_environment, "isolated": isolated_environment}
    # Every per-task ADB server binds to the same host gateway. Resolve
    # it before the Compose burst so a Docker timeout cannot quarantine a
    # healthy emulator. Only the ADB suites depend on this lookup.
    gateway_failed = False
    if devices and any(case.environment == "adb" for case in device_cases):
        for attempt in range(2):
            try:
                adb_environment["AICO_MOBILEGYM_BRIDGE_BIND_HOST"] = mobilegym_bridge_bind_host()
            except (OSError, RuntimeError, subprocess.SubprocessError) as exc:
                if not attempt and isinstance(exc, subprocess.TimeoutExpired):
                    emit("RETRY   Docker bridge lookup timed out")
                    continue
                emit(f"ERROR   Docker bridge lookup failed: {exc}")
                gateway_failed = True
            break

    restart_slots = threading.Semaphore(2)

    def prepare_device(serial: str, reserved: threading.Event) -> None:
        try:
            with AndroidPool(Path(pool_dir), [serial]).lease("ethernet-preflight", phone_bridge=True):
                reserved.set()
                prepare_bridge_device(serial, restart_slots, emit)
        except BridgeStartupError as exc:
            emit(f"WARN    {serial} native tasks only: {exc}")
        except Exception as exc:
            emit(f"WARN    {serial} unavailable for this job: {exc}")
        finally:
            # A gate retry may find this serial already quarantined.
            reserved.set()

    def execute(case: SuiteCase) -> CaseOutcome:
        run_id = f"{run_id_prefix}-{case.id}"
        if case.android_phone_bridge and environment.get(AIDENBRIDGE_READY_ENV) == "0":
            return setup_failed(case, run_id, "aidenbridge_setup_failed")
        if case.environment == "adb" and gateway_failed:
            return setup_failed(case, run_id, "adb_gateway_setup_failed")
        if case.environment == "mobilegym" and not capacity:
            return setup_failed(case, run_id, "mobilegym_setup_failed")
        # Keep each case's staging directory private.  Cases execute in parallel,
        # so sharing a parent and removing it from each worker creates a race
        # between another worker's mkdir/open and rmdir.
        staged_log_path = (
            BENCHMARK_ROOT / "runs" / ".ci-case-logs" / run_id / "ci-case.log"
        )
        final_log_path = BENCHMARK_ROOT / "runs" / run_id / "ci-case.log"
        needs_external = case.environment == "external"
        if needs_external:
            emit(f"WAIT    {case.id} (hardware is exclusive)")
            external_lock.acquire()
        case_started = time.monotonic()
        on_devices = ", shared device pool" if case.environment == "adb" else ""
        if case.environment == "mobilegym":
            on_devices = f", up to {case.max_concurrency} MobileGym phone(s)"
        emit(f"START   {case.id} ({case.environment}, {case.suite}{on_devices})")
        run_dir = final_log_path.parent
        retry_reason = ""
        reasons = []
        remaining = case.timeout_minutes * 60
        try:
            for attempt in (1, 2):
                existing_run = run_dir.exists()
                returncode = run_case(
                    case,
                    run_id=run_id,
                    environment=case_environments.get(case.environment, environment),
                    **({"adb_pool_dir": pool_dir} if case.environment == "adb" else {}),
                    log_path=staged_log_path,
                    timeout_seconds=remaining,
                    shared_phones=pool if case.environment == "mobilegym" else None,
                )
                reasons = _incomplete_run_reasons(returncode, run_dir / "manifest.json") if returncode else []
                if MOBILEGYM_VERSION_MIXED not in reasons:
                    break
                # run_case already converted the runner exit to a CI failure.
                reasons = [reason for reason in reasons if not reason.startswith("runner_exit=")]
                # The gate schedules its own retry. Never relocate a run
                # directory that predates this invocation.
                if environment.get("GATE") == "1" or existing_run:
                    break
                rejected = _archive_mixed_run(run_dir, attempt)
                remaining = case.timeout_minutes * 60 - (time.monotonic() - case_started)
                if attempt == 2 or remaining <= 0:
                    final_log_path = rejected / "ci-case.log"
                    break
                if staged_log_path.is_file():
                    staged_log_path.replace(rejected / "ci-case.log")
                retry_reason = MOBILEGYM_VERSION_MIXED
                emit(f"RETRY   {case.id} ({retry_reason}, rerunning the full case)")
        except SharedPhoneSetupError as exc:
            emit(f"ERROR   {case.id}: {exc}")
            return setup_failed(case, run_id, "mobilegym_setup_failed")
        except (RuntimeError, KeyError, OSError, subprocess.SubprocessError) as exc:
            # A case that cannot even start must not abort its siblings.
            returncode = 2
            reasons = _incomplete_run_reasons(returncode, run_dir / "manifest.json")
            try:
                staged_log_path.parent.mkdir(parents=True, exist_ok=True)
                with staged_log_path.open("a", encoding="utf-8") as handle:
                    handle.write(f"\nfailed to launch case: {exc}\n")
            except OSError:
                pass
            emit(f"ERROR   {case.id}: {exc}")
        finally:
            if needs_external:
                external_lock.release()
        outcome_log_path = staged_log_path
        if staged_log_path.is_file():
            try:
                final_log_path.parent.mkdir(parents=True, exist_ok=True)
                staged_log_path.replace(final_log_path)
                outcome_log_path = final_log_path
            except OSError as exc:
                emit(f"WARN    {case.id}: could not archive case log: {exc}")
        try:
            # Only remove this case's private staging directory; never remove
            # the shared `.ci-case-logs` parent while sibling cases run.
            staged_log_path.parent.rmdir()
        except OSError:
            pass
        duration = time.monotonic() - case_started
        error_summary = ""
        if returncode:
            error_summary = ", ".join(reasons) or f"runner_exit={returncode}"
            with print_lock:
                print(
                    f"::error title=Benchmark case {case.id}::{error_summary}",
                    flush=True,
                )
        verdict = "COMPLETE" if returncode == 0 else f"ERROR {error_summary}"
        emit(f"DONE    {case.id} {verdict} in {duration / 60:.1f}m")
        return CaseOutcome(
            case_id=case.id,
            run_id=run_id,
            returncode=returncode,
            duration_seconds=duration,
            log_path=outcome_log_path,
            error_summary=error_summary,
            retry_reason=retry_reason,
        )

    publish_executor = (
        concurrent.futures.ThreadPoolExecutor(
            max_workers=publish_max_parallel, thread_name_prefix="langfuse-publish"
        )
        if publish_max_parallel > 0
        else None
    )
    publish_futures: list[concurrent.futures.Future] = []

    def execute_and_publish(case: SuiteCase) -> CaseOutcome:
        outcome = execute(case)
        run_dir = BENCHMARK_ROOT / "runs" / outcome.run_id
        # Retain setup failures for coverage, but never publish mixed measurements.
        if (publish_executor is not None and (run_dir / "manifest.json").is_file()
                and MOBILEGYM_VERSION_MIXED not in outcome.error_summary and not mixed_mobilegym_run(run_dir)):
            publish_futures.append(publish_executor.submit(
                publish_run, run_dir, run_timeout_sec=publish_run_timeout_sec,
                emit=lambda message: print(message, flush=True), output_lock=print_lock,
            ))
        return outcome

    workers = max(1, min(max_parallel, len(phone_cases) + len(isolated)))
    isolated_slots = min(MAX_ISOLATED_SLOTS, agent_limit) if reuse and isolated else 0
    independent = _case_queue(isolated, repeats, isolated_slots)
    if not subnets:
        capacity = min(capacity, agent_limit)
        # When address space is tight, leave up to half for isolated work.
        if isolated_slots:
            demand = min(isolated_slots, sum(case.max_concurrency for case in independent))
            capacity = min(capacity, agent_limit - min(agent_limit // 2, demand))
    shared_phones = capacity > 0 and (reuse or (workers > 1 and len(phone_cases) > 1))
    pending_phones = _case_queue(phone_cases, repeats, capacity if shared_phones else 0)
    pool = None
    if shared_phones:
        # Even a late group of large cases cannot use more than this many phones.
        limits = sorted((case.max_concurrency for case in pending_phones), reverse=True)
        pool = SharedPhones(
            min(capacity, sum(limits[:workers])),
            BENCHMARK_ROOT / "runs" / "cli-services" / f"mobilegym-{run_id_prefix}-pool" / "mobilegym-env.log",
        )

    # In the automatic-network fallback, reserve only the slots that
    # overlap the retained phone networks. Let the last phone case return
    # them to already running isolated suites.
    reserved = 0
    if isolated_slots and pool and not subnets:
        reserved = max(0, isolated_slots + pool.count - agent_limit)

    # Give both pools a chance to start. If the phones need the only
    # network, run all phone cases before queuing any isolated waiters.
    first_wave = _first_container_wave(
        pending_phones, independent, workers=workers, capacity=capacity,
        isolated_slots=isolated_slots, reserved=reserved,
    )

    emit(
        f"fan-out: {len(cases)} case(s), up to {workers} container case(s) at a time, "
        f"{len(devices)} Android device(s), {capacity} MobileGym phone(s), "
        f"{isolated_slots} shared isolated slot(s)"
    )
    outcomes: list[CaseOutcome] = []
    job_pool = environment.get("BENCHMARK_ADB_POOL_DIR")
    pool_context = nullcontext(job_pool) if job_pool else tempfile.TemporaryDirectory(prefix="benchmark-adb-")
    with ExitStack() as batch, ExitStack() as resources, pool_context as pool_dir, concurrent.futures.ThreadPoolExecutor(
        max_workers=max(1, len(device_cases) + len(devices)), thread_name_prefix="bench-ci-device"
    ) as device_executor, concurrent.futures.ThreadPoolExecutor(
        max_workers=workers, thread_name_prefix="bench-ci"
    ) as container_executor:
        if reuse:
            start_dir = batch.enter_context(tempfile.TemporaryDirectory(prefix="benchmark-agent-start-"))
            for case_environment in case_environments.values():
                case_environment[START_DIR_ENV] = start_dir
        if isolated_slots:
            isolated_environment[POOL_ENV] = batch.enter_context(agent_pool(run_id_prefix))
            isolated_environment[ISOLATED_SLOTS_ENV] = str(isolated_slots)
            # ExitStack unwinds in reverse order, so mobile networks are
            # removed before these slots become claimable.
            for _ in range(reserved):
                resources.enter_context(claim_slot(Path(isolated_environment[POOL_ENV]), isolated_slots))
        if reuse and any(case.environment == "adb" for case in device_cases):
            adb_environment[POOL_ENV] = batch.enter_context(agent_pool(run_id_prefix))
        if pool:
            resources.callback(pool.close)
            if reuse:
                phone_environment[POOL_ENV] = resources.enter_context(agent_pool(run_id_prefix))
        if not gateway_failed and environment.get(AIDENBRIDGE_READY_ENV) != "0" and any(
            case.android_phone_bridge and _planned_attempts(case, repeats) != 0 for case in device_cases
        ):
            # Claim every device before submitting any suite. Workers can
            # use each serial as soon as its preparation lease is released.
            reservations = {serial: threading.Event() for serial in devices}
            for serial, reserved in reservations.items():
                device_executor.submit(prepare_device, serial, reserved)
            for reserved in reservations.values():
                reserved.wait()
        device_futures = [device_executor.submit(execute_and_publish, case) for case in device_cases]
        pending = []
        for case in [*first_wave, *pending_phones, *independent]:
            limit = capacity if case.environment == "mobilegym" and capacity else agent_limit
            pending.append(dc.replace(case, max_concurrency=min(limit, case.max_concurrency)))

        running: dict[concurrent.futures.Future, SuiteCase] = {}
        phone_cases_left = len(phone_cases)
        while pending or running:
            while pending and len(running) < workers:
                index = _next_container_case_index(
                    pending, running.values(), reuse=reuse,
                    capacity=capacity, agent_limit=agent_limit,
                )
                if index is None:
                    break
                case = pending.pop(index)
                running[container_executor.submit(execute_and_publish, case)] = case
            done, _ = concurrent.futures.wait(running, return_when=concurrent.futures.FIRST_COMPLETED)
            for future in done:
                outcomes.append(future.result())
                if running.pop(future).environment == "mobilegym":
                    phone_cases_left -= 1
                    if not phone_cases_left:
                        resources.close()
        outcomes.extend(future.result() for future in device_futures)
    if publish_executor is not None:
        pending = sum(1 for future in publish_futures if not future.done())
        if pending:
            emit(f"waiting for {pending} Langfuse publication(s)")
        publish_executor.shutdown(wait=True)
        published = 0
        for future in publish_futures:
            try:
                published += future.result().ok
            except Exception as exc:  # Publication must never fail the cases.
                emit(f"WARN    Langfuse publication raised: {exc}")
        emit(
            f"Langfuse: {published} of {len(publish_futures)} run(s) published during the cases; "
            "the publish step retries the rest"
        )
    order = {case.id: index for index, case in enumerate(cases)}
    outcomes.sort(key=lambda outcome: order[outcome.case_id])
    return outcomes


def _write_step_summary(outcomes: list[CaseOutcome]) -> None:
    summary_path = os.environ.get("GITHUB_STEP_SUMMARY", "")
    if not summary_path:
        return
    lines = ["## Benchmark cases", "", "| Case | Result | Judge errors | Duration |", "| --- | --- | --- | --- |"]
    for outcome in outcomes:
        verdict = "complete" if outcome.ok else f"error ({outcome.error_summary})"
        if outcome.retry_reason:
            verdict += " after rerun"
            if outcome.retry_reason not in outcome.error_summary:
                verdict += f" ({outcome.retry_reason})"
        count_label = "—"
        manifest = BENCHMARK_ROOT / "runs" / outcome.run_id / "manifest.json"
        try:
            totals = json.loads(manifest.read_text(encoding="utf-8"))["totals"]
            attempts = int(totals["tasks"])
            judge_errors = int(totals.get("judge_error", 0))
        except (OSError, KeyError, TypeError, ValueError, AttributeError):
            pass  # The case verdict already reports missing or invalid artifacts.
        else:
            count_label = f"{judge_errors}/{attempts}"
            if judge_errors:
                print(f"::warning title=Benchmark judge {outcome.case_id}::{count_label} attempts had judge errors", flush=True)
        lines.append(
            f"| {outcome.case_id} | {verdict} | {count_label} | {outcome.duration_seconds / 60:.1f}m |"
        )
    for outcome in outcomes:
        case_summary = BENCHMARK_ROOT / "runs" / outcome.run_id / "summary.md"
        if not case_summary.is_file():
            continue
        try:
            body = case_summary.read_text(encoding="utf-8").strip()
        except OSError:
            continue
        if body:
            lines.extend(["", f"<details><summary>{outcome.case_id}</summary>", "", body, "", "</details>"])
    try:
        with open(summary_path, "a", encoding="utf-8") as handle:
            handle.write("\n".join(lines) + "\n")
    except OSError:
        pass


def cli(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Run catalogued benchmark CI cases concurrently in one job"
    )
    parser.add_argument(
        "--matrix-json",
        required=True,
        help="Case selection emitted by plan.py matrix",
    )
    parser.add_argument(
        "--run-id-prefix",
        required=True,
        help="Run ids become <prefix>-<case id>",
    )
    parser.add_argument(
        "--max-parallel",
        type=int,
        default=DEFAULT_MAX_PARALLEL,
        help=(
            f"Container-backed cases to run at once (default {DEFAULT_MAX_PARALLEL}); "
            "ADB cases are bounded by the devices in ANDROID_SERIAL instead"
        ),
    )
    parser.add_argument(
        "--max-agents", type=int,
        help="Bound Agent networks allocated from Docker automatic address pools",
    )
    parser.add_argument(
        "--publish-langfuse",
        action="store_true",
        help="Publish each run to Langfuse as soon as its case finishes",
    )
    parser.add_argument("--publish-max-parallel", type=int, default=4)
    parser.add_argument("--publish-run-timeout-sec", type=float, default=DEFAULT_RUN_TIMEOUT_SEC)
    args = parser.parse_args(argv)
    if args.max_agents is not None and args.max_agents < 1:
        parser.error("--max-agents must be positive")
    if args.max_parallel < 1:
        parser.error("--max-parallel must be positive")
    if args.publish_max_parallel < 1 or args.publish_run_timeout_sec <= 0:
        parser.error("--publish-max-parallel and --publish-run-timeout-sec must be positive")
    try:
        cases = _cases_from_matrix(args.matrix_json)
        outcomes = run_cases(
            cases,
            run_id_prefix=args.run_id_prefix,
            environment=os.environ,
            max_parallel=args.max_parallel,
            max_agents=args.max_agents,
            publish_max_parallel=args.publish_max_parallel if args.publish_langfuse else 0,
            publish_run_timeout_sec=args.publish_run_timeout_sec,
        )
    except CatalogError as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 2
    _write_step_summary(outcomes)

    failed = [outcome for outcome in outcomes if not outcome.ok]
    print("", flush=True)
    print("=== benchmark case results ===", flush=True)
    for outcome in outcomes:
        verdict = "COMPLETE" if outcome.ok else f"ERROR {outcome.error_summary}"
        print(
            f"  {outcome.case_id:<28} {verdict:<12} {outcome.duration_seconds / 60:5.1f}m",
            flush=True,
        )
    for outcome in failed:
        tail = _log_tail(outcome.log_path)
        if not tail:
            continue
        # Surface enough context to triage without downloading the artifact.
        print(f"\n::group::{outcome.case_id} log tail", flush=True)
        print(tail, flush=True)
        print("::endgroup::", flush=True)
    if failed:
        names = ", ".join(outcome.case_id for outcome in failed)
        print(f"\n{len(failed)} of {len(outcomes)} case(s) did not complete: {names}", flush=True)
        return 1
    print(
        f"\nall {len(outcomes)} case(s) produced complete result artifacts",
        flush=True,
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(cli())
