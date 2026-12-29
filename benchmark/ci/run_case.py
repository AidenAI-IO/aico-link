from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import select
import signal
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import ExitStack
from pathlib import Path
from typing import Any, Mapping

from ci.plan import BENCHMARK_ROOT, CatalogError, SuiteCase, load_catalog
from runner.adb_pool import android_serials
from runner.agent_slot import ISOLATED_SLOTS_ENV, POOL_ENV
from runner.android_phone_bridge import ANDROID_BRIDGE_PACKAGE, remove_board_network
from runner.environment import start_remote_bridge, stop_remote_bridge
from runner.platform import read_environment_health
from runner.preflight import MOBILEGYM_PREFLIGHT_COMPLETE_ENV, preflight_mobilegym_environment
from runner.process import terminate_process_tree


ACTION_ENVIRONMENT_ALIASES = {
    "BENCHMARK_AGENT_PROVIDER": "AICO_BENCHMARK_AGENT_PROVIDER",
    "BENCHMARK_AGENT_MODEL": "AICO_BENCHMARK_AGENT_MODEL",
    "BENCHMARK_AGENT_BASE_URL": "AICO_BENCHMARK_AGENT_BASE_URL",
    "BENCHMARK_AGENT_API_KEY": "AICO_BENCHMARK_AGENT_API_KEY",
    "BENCHMARK_REALTIME_PROVIDER": "AICO_BENCHMARK_REALTIME_PROVIDER",
    "BENCHMARK_REALTIME_MODEL": "AICO_BENCHMARK_REALTIME_MODEL",
    "BENCHMARK_REALTIME_ENDPOINT": "AICO_BENCHMARK_REALTIME_ENDPOINT",
    "BENCHMARK_REALTIME_WORKSPACE_ID": "AICO_BENCHMARK_REALTIME_WORKSPACE_ID",
    "BENCHMARK_REALTIME_UPSTREAM_PROVIDER": "AICO_BENCHMARK_REALTIME_UPSTREAM_PROVIDER",
    "BENCHMARK_REALTIME_AUTH_MODE": "AICO_BENCHMARK_REALTIME_AUTH_MODE",
    "BENCHMARK_REALTIME_API_KEY": "AICO_BENCHMARK_REALTIME_API_KEY",
    "BENCHMARK_JUDGE_MODEL": "AICO_BENCHMARK_JUDGE_MODEL",
    "BENCHMARK_JUDGE_BASE_URL": "AICO_BENCHMARK_JUDGE_BASE_URL",
    "BENCHMARK_JUDGE_API_KEY": "AICO_BENCHMARK_JUDGE_API_KEY",
    "BENCHMARK_TELEMETRY": "AICO_BENCHMARK_TELEMETRY",
    "LANGFUSE_HTTPS_PROXY": "AICO_LANGFUSE_HTTPS_PROXY",
    "DAEMON_IMAGE": "AICO_DAEMON_IMAGE",
    "BENCHMARK_PHONE_ENVIRONMENT_URL": "AICO_BENCHMARK_PHONE_ENVIRONMENT_URL",
    "BENCHMARK_IOS_ENVIRONMENT_URL": "AICO_BENCHMARK_IOS_ENVIRONMENT_URL",
    "BENCHMARK_MAC_ENVIRONMENT_URL": "AICO_BENCHMARK_MAC_ENVIRONMENT_URL",
    "BENCHMARK_VPHONE_ENVIRONMENT_URL": "AICO_BENCHMARK_VPHONE_ENVIRONMENT_URL",
    "BENCHMARK_AICO_APP_IOS_ENVIRONMENT_URL": (
        "AICO_BENCHMARK_AICO_APP_IOS_ENVIRONMENT_URL"
    ),
    "BENCHMARK_AICO_APP_ANDROID_ENVIRONMENT_URL": (
        "AICO_BENCHMARK_AICO_APP_ANDROID_ENVIRONMENT_URL"
    ),
}
# Cover the ten-minute lease horizon, replacement and a cold browser start.
MOBILEGYM_CI_READY_TIMEOUT_SEC = 1200
IMAGES_PREPARED_ENV = "BENCHMARK_CI_IMAGES_PREPARED"
MOBILEGYM_VERSION_MIXED = "mobilegym_version_mixed"


class SharedPhoneSetupError(RuntimeError):
    """The batch could not prepare a usable phone pool."""


class SharedPhones:
    """One managed bridge per CI batch, started lazily by the first phone case."""

    def __init__(self, count: int, log_path: Path):
        self.count = count
        self.log_path = log_path
        self._lock = threading.Lock()
        self._resources = ExitStack()
        self._closed = threading.Event()
        self._executor = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix="phone-start")
        self._startup: concurrent.futures.Future[tuple[str, str]] | None = None

    def start(self, environment: Mapping[str, str], *, deadline: float | None = None) -> tuple[str, str]:
        # The batch owns initialization. Even the first case is only a waiter.
        def remaining() -> float | None:
            return None if deadline is None else max(0.0, deadline - time.monotonic())

        expired = "Case deadline expired during shared MobileGym startup"
        if not self._lock.acquire(timeout=-1 if deadline is None else remaining()):
            raise SharedPhoneSetupError(expired)
        try:
            if remaining() == 0:
                raise SharedPhoneSetupError(expired)
            if self._closed.is_set():
                raise SharedPhoneSetupError("Shared MobileGym pool is closed")
            if self._startup is None:
                self._startup = self._executor.submit(self._initialize, dict(environment))
            startup = self._startup
        finally:
            self._lock.release()
        try:
            ready = startup.result(timeout=remaining())
        except concurrent.futures.TimeoutError as exc:
            raise SharedPhoneSetupError(expired) from exc
        if remaining() == 0:
            raise SharedPhoneSetupError(expired)
        return ready

    def _initialize(self, environment: Mapping[str, str]) -> tuple[str, str]:
        try:
            proc, url = start_remote_bridge(
                phone_api_url=environment.get("MOBILEGYM_PHONE_API_URL", ""),
                parallel_envs=self.count, log_path=self.log_path, environment=environment,
                ready_timeout_sec=MOBILEGYM_CI_READY_TIMEOUT_SEC, managed=True,
                timing=True, allow_partial=True, cancelled=self._closed,
            )
            with self._lock:
                self._resources.callback(stop_remote_bridge, proc)
                if self._closed.is_set():
                    raise RuntimeError("Pool closed during startup")
            health = read_environment_health(url)
            actual = health.get("concurrent")
            if (health.get("bridge_type") != "mobilegym" or type(actual) is not int
                    or not 1 <= actual <= self.count):
                raise RuntimeError("Invalid shared MobileGym bridge capacity")
            preflight_mobilegym_environment(url, health=health)
            with self._lock:
                if self._closed.is_set():
                    raise RuntimeError("Pool closed during preflight")
                directory = self._resources.enter_context(tempfile.TemporaryDirectory(prefix="mobilegym-slots-"))
            print(f"Sharing {actual}/{self.count} MobileGym phones across cases", flush=True)
            return url, directory
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as exc:
            self._cleanup()
            raise SharedPhoneSetupError(f"Shared MobileGym startup failed: {exc}. See {self.log_path}") from exc

    def _cleanup(self) -> None:
        with self._lock:
            resources = self._resources.pop_all()
        resources.close()

    def close(self) -> None:
        self._closed.set()
        self._cleanup()
        self._executor.shutdown(wait=False)


def _runtime_environment(environment: Mapping[str, str]) -> dict[str, str]:
    runtime = dict(environment)
    for action_name, runtime_name in ACTION_ENVIRONMENT_ALIASES.items():
        if action_name in environment:
            runtime[runtime_name] = environment[action_name]
    return runtime


def _images_prepared(environment: Mapping[str, str]) -> bool:
    return environment.get(IMAGES_PREPARED_ENV, "").strip().lower() in {
        "1",
        "true",
        "yes",
    }


def _run_json(
    command: list[str],
    *,
    environment: Mapping[str, str],
    log_file: Any | None = None,
    timeout_seconds: float | None = None,
) -> dict[str, Any]:
    popen_kwargs: dict[str, Any] = {
        "cwd": BENCHMARK_ROOT,
        "env": environment,
        "text": True,
        "stdout": subprocess.PIPE,
        "stderr": log_file,
    }
    # A separate process group lets cancellation stop the command's whole tree.
    popen_kwargs["start_new_session"] = os.name == "posix"
    proc = subprocess.Popen(command, **popen_kwargs)
    try:
        stdout, _ = proc.communicate(timeout=timeout_seconds)
    except BaseException:
        terminate_process_tree(proc)
        raise
    if proc.returncode:
        raise subprocess.CalledProcessError(
            proc.returncode,
            command,
            output=stdout,
        )
    try:
        payload = json.loads(stdout)
    except json.JSONDecodeError as exc:
        raise RuntimeError(
            f"service command returned invalid JSON: {' '.join(command)}"
        ) from exc
    if not isinstance(payload, dict):
        raise RuntimeError("service command did not return a JSON object")
    return payload


def _environment_url(
    case: SuiteCase,
    *,
    run_id: str,
    environment: Mapping[str, str],
    log_file: Any | None = None,
    timeout_seconds: float | None = None,
) -> tuple[str, dict[str, Any] | None]:
    python = sys.executable
    if case.environment == "isolated":
        return "", None
    if case.environment == "mobilegym":
        command = [
            python,
            "-m",
            "runner",
            "start-mobilegym-env",
            "--allow-partial",
            "--inherit-process-group",
            "--ready-timeout-sec", str(MOBILEGYM_CI_READY_TIMEOUT_SEC),
            "--name",
            run_id,
            "--envs",
            str(case.max_concurrency),
            "--json",
        ]
        if phone_url := environment.get("MOBILEGYM_PHONE_API_URL", "").strip():
            command.extend(["--phone-api-url", phone_url, "--phone-api-timing"])
        payload = _run_json(
            command,
            environment=environment,
            log_file=log_file,
            timeout_seconds=timeout_seconds,
        )
        return str(payload["environment_url"]), payload
    if case.environment == "adb":
        serial = environment.get("ANDROID_SERIAL", "").strip()
        if not serial:
            raise RuntimeError("ADB case requires ANDROID_SERIAL")
        if not case.android_phone_bridge:
            # A retained emulator may have just run the Bridge-enabled variant.
            adb_timeout = min(30, timeout_seconds) if timeout_seconds is not None else 30
            installed = subprocess.run(
                ["adb", "-s", serial, "shell", "pm", "list", "packages", ANDROID_BRIDGE_PACKAGE],
                check=True, capture_output=True, text=True, timeout=adb_timeout,
            )
            if f"package:{ANDROID_BRIDGE_PACKAGE}" in installed.stdout.splitlines():
                subprocess.run(
                    ["adb", "-s", serial, "shell", "am", "force-stop", ANDROID_BRIDGE_PACKAGE],
                    check=True, stdout=log_file, stderr=log_file, timeout=adb_timeout,
                )
        command = [
            python,
            "-m",
            "runner",
            "start-adb-android-env",
            "--name",
            run_id,
            "--adb-serial",
            serial,
            "--json",
        ]
        if case.android_phone_bridge:
            # The board has no native text insertion. Without it the Agent
            # pastes Unicode through the Aico App as it does on the board,
            # instead of the ADBKeyBoard route these cases cannot observe.
            command += ["--unicode-input-method", "none"]
        payload = _run_json(
            command,
            environment=environment,
            log_file=log_file,
            timeout_seconds=timeout_seconds,
        )
        return str(payload["environment_url"]), payload
    variable = case.environment_variable
    value = environment.get(variable, "").strip()
    if not value:
        raise RuntimeError(f"{case.id} requires {variable}")
    return value, None


def _environment_urls(
    case: SuiteCase,
    *,
    run_id: str,
    environment: Mapping[str, str],
    services: list[dict[str, Any]],
    log_file: Any | None = None,
    timeout_seconds: float | None = None,
) -> list[str]:
    """Start one bridge per leased ADB device; other environments have one URL.

    Started services are appended to ``services`` as they come up, so the caller
    can stop them even when a later device fails to start.
    """
    serials = android_serials(environment) if case.environment == "adb" else []
    if len(serials) <= 1:
        url, service = _environment_url(
            case, run_id=run_id, environment=environment,
            log_file=log_file, timeout_seconds=timeout_seconds,
        )
        if service:
            services.append(service)
        return [url] if url else []
    deadline = time.monotonic() + timeout_seconds if timeout_seconds is not None else None
    urls = []
    for index, serial in enumerate(serials):
        url, service = _environment_url(
            case,
            # The first device keeps the plain run id so single-device service
            # names are unchanged; the workflow reaps every <run id>* service.
            run_id=run_id if index == 0 else f"{run_id}-d{index}",
            environment={**environment, "ANDROID_SERIAL": serial},
            log_file=log_file,
            timeout_seconds=(
                max(0.001, deadline - time.monotonic()) if deadline is not None else None
            ),
        )
        if service:
            services.append(service)
        urls.append(url)
    return urls


def _stop_service(payload: dict[str, Any] | None) -> None:
    if not payload:
        return
    pid = payload.get("pid")
    if isinstance(pid, int) and pid > 0:
        try:
            if payload.get("type") == "mobilegym-env":
                _stop_phone_bridge(pid, payload.get("lifetime_file"))
            else:
                os.kill(pid, signal.SIGTERM)
        except ProcessLookupError:
            pass


def _stop_phone_bridge(pid: int, lifetime_file: str | None = None) -> None:
    """Wait for lease cleanup before the next case can reserve these slots.

    start-mobilegym-env detaches the bridge, so this process cannot waitpid it.
    Linux pidfds also report exit when an orphan has not yet been reaped.
    """
    try:
        fd = os.pidfd_open(pid) if hasattr(os, "pidfd_open") else None
    except ProcessLookupError:
        return
    except OSError:
        fd = None
    try:
        if lifetime_file:
            # The bridge can remove the file before it finishes releasing leases.
            Path(lifetime_file).unlink(missing_ok=True)
        else:
            os.kill(pid, signal.SIGTERM)
        if fd is not None:
            poller = select.poll()
            poller.register(fd, select.POLLIN)
            if poller.poll(90_000):
                return
        else:
            deadline = time.monotonic() + 90
            while time.monotonic() < deadline:
                os.kill(pid, 0)  # ProcessLookupError is handled by _stop_service.
                # Some Linux runtimes expose pidfd_open but return ENOSYS.
                # A zombie still answers kill(0), even after cleanup completed.
                if sys.platform == "linux":
                    try:
                        stat = Path(f"/proc/{pid}/stat").read_bytes()
                    except OSError:
                        pass  # A restricted procfs can still be polled with kill(0).
                    else:
                        if stat.rpartition(b") ")[2].startswith(b"Z "):
                            return
                time.sleep(0.1)
    finally:
        if fd is not None:
            os.close(fd)
    raise RuntimeError(f"MobileGym bridge {pid} did not exit within 90 seconds")


def _stop_daemon_projects_by_run_id(run_id: str) -> None:
    workers_dir = BENCHMARK_ROOT / "runs" / run_id / "workers"
    try:
        worker_dirs = [path for path in workers_dir.iterdir() if path.is_dir()]
    except OSError:
        return
    compose_file = BENCHMARK_ROOT / "docker" / "docker-compose.agent-daemon.yml"
    for worker_dir in worker_dirs:
        project = f"aico-benchmark-agent-{run_id}-{worker_dir.name}"
        try:
            subprocess.run(
                [
                    "docker",
                    "compose",
                    "-f",
                    str(compose_file),
                    "-p",
                    project,
                    "down",
                    "--volumes",
                    "--remove-orphans",
                ],
                cwd=BENCHMARK_ROOT / "docker",
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
                timeout=30,
            )
        except (OSError, subprocess.SubprocessError):
            pass


def mixed_mobilegym_versions(commits: list[str | None]) -> bool:
    # Use the versions reported by individual attempts. Older runs and
    # skipped tasks may have no version, and startup health can be stale.
    return len({value.strip() for value in commits if isinstance(value, str) and value.strip()}) > 1


def mixed_mobilegym_run(run_dir: Path) -> bool:
    """Check existing artifacts even if the driver never moved a rejected run."""
    try:
        manifest = json.loads((run_dir / "manifest.json").read_text(encoding="utf-8"))
    except (OSError, ValueError):
        manifest = {}
    version = manifest.get("mobilegym_commit") if isinstance(manifest, dict) else None
    if isinstance(version, str) and mixed_mobilegym_versions(version.split(",")):
        return True

    # An interrupted or older run may lack an aggregated version in its manifest.
    commits = []
    try:
        with (run_dir / "results.jsonl").open(encoding="utf-8") as results:
            for line in results:
                try:
                    row = json.loads(line)
                except json.JSONDecodeError:
                    continue
                metrics = row.get("metrics") if isinstance(row, dict) else None
                if isinstance(metrics, dict):
                    commits.append(metrics.get("mobilegym_commit"))
    except (OSError, UnicodeError):
        pass
    return mixed_mobilegym_versions(commits)


def _incomplete_run_reasons(returncode: int, manifest_path: Path) -> list[str]:
    """Describe incomplete run artifacts that should fail benchmark CI."""
    if not manifest_path.is_file():
        return ["manifest_missing", f"runner_exit={returncode}"] if returncode else [
            "manifest_missing"
        ]
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        totals = manifest["totals"]
        tasks = int(totals["tasks"])
        passed = int(totals["passed"])
        failed = int(totals["failed"])
        skipped = int(totals["skipped"])
        judge_errors = int(totals.get("judge_error", 0))
        timeouts = int(totals.get("timeout", 0))
    except (
        AttributeError,
        OSError,
        KeyError,
        TypeError,
        ValueError,
        json.JSONDecodeError,
    ):
        return ["manifest_invalid", f"runner_exit={returncode}"] if returncode else [
            "manifest_invalid"
        ]

    reasons: list[str] = []
    completed = passed + failed + skipped + judge_errors + timeouts
    if tasks < 1:
        reasons.append(f"tasks={tasks}")
    if completed != tasks:
        reasons.append(f"completed={completed}/{tasks}")
    try:
        results_path = manifest_path.with_name("results.jsonl")
        result_rows = 0
        unknown_statuses = 0
        result_identities: list[tuple[str, int]] = []
        invalid_identities = 0
        invalid_preconditions = 0
        adb_pool_errors = 0
        commits = []
        result_counts = {
            "passed": 0,
            "failed": 0,
            "skipped": 0,
            "judge_error": 0,
            "timeout": 0,
        }
        for line in results_path.read_text(encoding="utf-8").splitlines():
            if not line.strip():
                continue
            row = json.loads(line)
            if not isinstance(row, dict):
                raise TypeError("result row must be an object")
            result_rows += 1
            task_id = str(row.get("task_id") or "").strip()
            try:
                attempt = int(row.get("attempt"))
            except (TypeError, ValueError):
                attempt = 0
            if task_id and attempt > 0:
                result_identities.append((task_id, attempt))
            else:
                invalid_identities += 1
            status = str(row.get("status") or "")
            if status in result_counts:
                result_counts[status] += 1
            else:
                unknown_statuses += 1
            metrics = row.get("metrics") or {}
            if not isinstance(metrics, dict):
                raise TypeError("result metrics must be an object")
            commits.append(metrics.get("mobilegym_commit"))
            if metrics.get("adb_pool_error"):
                adb_pool_errors += 1
            if metrics.get("preconditions_passed") is False:
                invalid_preconditions += 1
    except (
        AttributeError,
        OSError,
        KeyError,
        TypeError,
        ValueError,
        json.JSONDecodeError,
    ):
        reasons.append("results_invalid")
    else:
        if mixed_mobilegym_versions(commits):
            reasons.append(MOBILEGYM_VERSION_MIXED)
        if adb_pool_errors:
            reasons.append(f"adb_pool_errors={adb_pool_errors}")
        if invalid_preconditions:
            reasons.append(f"invalid_preconditions={invalid_preconditions}")
        manifest_counts = {
            "passed": passed,
            "failed": failed,
            "skipped": skipped,
            "judge_error": judge_errors,
            "timeout": timeouts,
        }
        if result_rows != tasks:
            reasons.append(f"results={result_rows}/{tasks}")
        if result_counts != manifest_counts:
            reasons.append("results_totals_mismatch")
        if unknown_statuses:
            reasons.append(f"unknown_status={unknown_statuses}")
        if invalid_identities:
            reasons.append(f"invalid_result_identity={invalid_identities}")
        if len(set(result_identities)) != len(result_identities):
            reasons.append("duplicate_result_identity")
        planned = manifest.get("planned_task_attempts")
        if planned is not None:
            try:
                planned_identities = {
                    (str(item["task_id"]).strip(), int(item["attempt"]))
                    for item in planned
                }
                planned_valid = (
                    isinstance(planned, list)
                    and len(planned_identities) == len(planned)
                    and all(
                        task_id and attempt > 0
                        for task_id, attempt in planned_identities
                    )
                )
            except (KeyError, TypeError, ValueError):
                planned_valid = False
                planned_identities = set()
            if not planned_valid:
                reasons.append("planned_task_attempts_invalid")
            elif set(result_identities) != planned_identities:
                reasons.append("planned_results_mismatch")
    for filename, label in (
        ("metrics.json", "metrics"),
        ("summary.md", "summary"),
        ("report.html", "report"),
    ):
        path = manifest_path.with_name(filename)
        try:
            available = path.is_file() and path.stat().st_size > 0
        except OSError:
            available = False
        if not available:
            reasons.append(f"{label}_missing")
    expected_returncode = (
        1
        if judge_errors or timeouts or passed + failed + skipped != tasks
        else 0
    )
    if returncode != expected_returncode:
        reasons.append(f"runner_exit={returncode},expected={expected_returncode}")
    return reasons


def _effective_exit_code(returncode: int, manifest_path: Path) -> int:
    """Fail CI on incomplete artifacts or invalid preconditions, not task verdicts."""
    return 1 if _incomplete_run_reasons(returncode, manifest_path) else 0


def run_case(
    case: SuiteCase,
    *,
    run_id: str,
    environment: Mapping[str, str],
    log_path: Path | None = None,
    adb_pool_dir: str | None = None,
    timeout_seconds: float | None = None,
    shared_phones: SharedPhones | None = None,
) -> int:
    runtime_environment = _runtime_environment(environment)
    runtime_environment["BENCHMARK_EXECUTION_ENVIRONMENT"] = case.environment
    if adb_pool_dir:
        if case.environment != "adb" or not android_serials(runtime_environment):
            raise RuntimeError("ADB pool requires an ADB case and ANDROID_SERIAL")
        runtime_environment.pop("AICO_ENVIRONMENT_URL", None)
    elif case.environment == "adb":
        # A case drives at most max_concurrency devices; a Phone Bridge case, one.
        runtime_environment["ANDROID_SERIAL"] = ",".join(
            android_serials(runtime_environment)[:case.max_concurrency]
        )
    if case.environment != "mobilegym":
        runtime_environment.pop("MOBILEGYM_API_KEY", None)
    if case.environment == "isolated":
        runtime_environment.pop("AICO_ENVIRONMENT_URL", None)
    services: list[dict[str, Any]] = []
    deadline = (
        time.monotonic() + timeout_seconds
        if timeout_seconds is not None
        else None
    )

    def remaining_timeout() -> float | None:
        if deadline is None:
            return None
        return max(0.001, deadline - time.monotonic())

    # A failed shared preflight has its own setup report and no case log to stage.
    slot_dir = None
    if shared_phones is not None:
        url, slot_dir = shared_phones.start(runtime_environment, deadline=deadline)
        environment_urls = [url]
        runtime_environment[MOBILEGYM_PREFLIGHT_COMPLETE_ENV] = "1"

    # Concurrent cases interleave unreadably on a shared stdout, so each one can
    # capture into its own file instead. Without log_path the output stays inherited,
    # which is what the single-case CLI wants.
    log_file = None
    if log_path is not None:
        log_path.parent.mkdir(parents=True, exist_ok=True)
        log_file = log_path.open("w", encoding="utf-8")
    try:
        try:
            if shared_phones is None:
                environment_urls = [] if adb_pool_dir else _environment_urls(
                    case,
                    run_id=run_id,
                    environment=runtime_environment,
                    services=services,
                    log_file=log_file,
                    timeout_seconds=remaining_timeout(),
                )
        except subprocess.TimeoutExpired:
            message = f"case {case.id} exceeded {timeout_seconds:.0f}s during environment startup"
            if log_file is not None:
                log_file.write(f"\n{message}\n")
            print(f"Error: {message}", file=sys.stderr, flush=True)
            return 1
        # Only the environment bridge allocates phones.
        runtime_environment.pop("MOBILEGYM_API_KEY", None)
        command = [
            sys.executable,
            "-m",
            "runner",
            "run",
            "--suite",
            case.suite,
            "--run-id",
            run_id,
            "--auto-agent-setup",
            "--max-concurrency",
            str(len(android_serials(runtime_environment)) if adb_pool_dir else case.max_concurrency),
            "--verbose",
        ]
        if case.execution_mode != "backend-text":
            command.extend(["--execution-mode", case.execution_mode])
        for task_id in case.task_ids:
            command.extend(["--task-id", task_id])
        repeats = runtime_environment.get("BENCHMARK_REPEATS", "").strip()
        if repeats:
            try:
                repeat_count = int(repeats)
            except ValueError as exc:
                raise RuntimeError(
                    "BENCHMARK_REPEATS must be a positive integer, "
                    f"got {repeats!r}"
                ) from exc
            if repeat_count <= 0:
                raise RuntimeError(
                    "BENCHMARK_REPEATS must be a positive integer, "
                    f"got {repeats!r}"
                )
            command.extend(["--repeats", str(repeat_count)])
        if environment_urls:
            command.extend(["--environment-url", environment_urls[0]])
        if slot_dir:
            command.extend(["--mobilegym-slot-dir", slot_dir])
        for url in environment_urls[1:]:
            command.extend(["--additional-environment-url", url])
        if case.target_platform != "auto":
            command.extend(["--target-platform", case.target_platform])
        if adb_pool_dir:
            command.extend(["--adb-pool-dir", adb_pool_dir])
            if case.android_phone_bridge:
                command.append("--adb-pool-phone-bridge")
        elif case.android_phone_bridge:
            command.extend([
                "--android-phone-bridge-serial",
                runtime_environment["ANDROID_SERIAL"],
            ])
        if _images_prepared(runtime_environment):
            command.append("--no-build-daemon-image")
        if timeout_seconds is None:
            returncode = subprocess.run(
                command,
                cwd=BENCHMARK_ROOT,
                env=runtime_environment,
                check=False,
                stdout=log_file,
                stderr=subprocess.STDOUT if log_file is not None else None,
            ).returncode
        else:
            popen_kwargs: dict[str, Any] = {
                "cwd": BENCHMARK_ROOT,
                "env": runtime_environment,
                "stdout": log_file,
                "stderr": subprocess.STDOUT,
                "start_new_session": os.name == "posix",
            }
            proc = subprocess.Popen(command, **popen_kwargs)
            try:
                returncode = proc.wait(timeout=remaining_timeout())
            except subprocess.TimeoutExpired:
                # One overrunning case must not consume the whole job's budget;
                # terminate the runner and every daemon it spawned.
                terminate_process_tree(proc)
                message = f"case {case.id} exceeded {timeout_seconds:.0f}s and was killed"
                if log_file is not None:
                    log_file.write(f"\n{message}\n")
                print(f"Error: {message}", file=sys.stderr, flush=True)
                return 1
            except BaseException:
                terminate_process_tree(proc)
                raise
        manifest_path = BENCHMARK_ROOT / "runs" / run_id / "manifest.json"
        return _effective_exit_code(returncode, manifest_path)
    finally:
        # The runner's context manager cannot unwind after SIGTERM/SIGKILL.
        # Standalone runs own their device. Pooled jobs quarantine unfinished
        # leases until workflow cleanup, so never touch sibling devices here.
        if not adb_pool_dir and case.android_phone_bridge and runtime_environment.get("ANDROID_SERIAL"):
            try:
                remove_board_network(runtime_environment["ANDROID_SERIAL"])
            except (RuntimeError, OSError, subprocess.TimeoutExpired) as exc:
                print(f"Warning: failed to remove emulator board network: {exc}", file=sys.stderr)
        # Slot projects belong to the batch. A sibling suite may already
        # own the container when this case finishes.
        pooled = adb_pool_dir or slot_dir or runtime_environment.get(ISOLATED_SLOTS_ENV)
        if not (runtime_environment.get(POOL_ENV) and pooled):
            _stop_daemon_projects_by_run_id(run_id)
        for service in services:
            _stop_service(service)
        if log_file is not None:
            log_file.close()


def cli(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Run one catalogued benchmark CI case")
    parser.add_argument("--case-id", required=True)
    parser.add_argument("--run-id", required=True)
    args = parser.parse_args(argv)
    try:
        catalog = load_catalog()
        case = next((item for item in catalog.cases if item.id == args.case_id), None)
        if case is None:
            raise CatalogError(f"unknown benchmark CI case: {args.case_id}")
        return run_case(case, run_id=args.run_id, environment=os.environ)
    except (CatalogError, RuntimeError, KeyError, subprocess.CalledProcessError) as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(cli())
