from __future__ import annotations

import io
import json
import subprocess
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest
from PIL import Image

from ci import run_case as run_case_module
from ci import run_cases as run_cases_module
from ci.plan import SuiteCase
from runner import adb_pool
from runner.adb_pool import AndroidPool, android_serials
from runner.android_phone_bridge import BridgeStartupError


def _case(case_id: str, environment: str) -> SuiteCase:
    return SuiteCase(
        id=case_id,
        suite=f"suites/{case_id}.json",
        environment=environment,
        target_platform="android" if environment == "mobilegym" else "auto",
    )


@pytest.mark.parametrize("repeats", ["1", "3"])
def test_run_case_forwards_configured_repeat_count(monkeypatch, tmp_path, repeats):
    commands: list[list[str]] = []

    def fake_run(command, **kwargs):
        assert kwargs["env"]["BENCHMARK_EXECUTION_ENVIRONMENT"] == "isolated"
        commands.append(command)
        return subprocess.CompletedProcess(command, 0)

    monkeypatch.setattr(run_case_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_case_module, "_environment_url", lambda *args, **kwargs: ("", None))
    monkeypatch.setattr(run_case_module.subprocess, "run", fake_run)
    monkeypatch.setattr(run_case_module, "_effective_exit_code", lambda code, path: code)

    assert run_case_module.run_case(
        _case("isolated", "isolated"),
        run_id="ci-repeats",
        environment={"BENCHMARK_REPEATS": repeats},
    ) == 0

    assert len(commands) == 1
    assert commands[0][-2:] == ["--repeats", repeats]


def test_isolated_queue_prioritizes_sequential_batches_and_preserves_ties(monkeypatch, tmp_path):
    suite = tmp_path / "suites" / "work.json"
    suite.parent.mkdir()
    suite.write_text(json.dumps({"tasks": [
        {"id": "a"}, {"id": "b"}, {"id": "c"}, {"id": "d", "repeats": 3},
        {"id": "ios", "platforms": ["ios"]},
    ]}))
    cases = tuple(
        SuiteCase(id=name, suite="suites/work.json", environment="isolated",
                  task_ids=ids, max_concurrency=limit, target_platform="android")
        for name, ids, limit in [
            ("parallel", ["a", "b", "c", "ios"], 2),
            ("serial", ["a", "b", "c"], 1),
            ("repeat", ["d"], 1),
        ]
    )
    started = []
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", lambda case, **kw: started.append(case.id) or 0)
    outcomes = run_cases_module.run_cases(cases, run_id_prefix="test", environment={}, max_parallel=1)
    assert started == ["serial", "repeat", "parallel"]
    assert [outcome.case_id for outcome in outcomes] == [case.id for case in cases]
    started.clear()
    run_cases_module.run_cases(cases, run_id_prefix="retry", environment={"BENCHMARK_REPEATS": "1"},
                               max_parallel=1)
    assert started == ["serial", "parallel", "repeat"]


def test_pooled_cases_can_fill_the_pool_without_reserving_it(monkeypatch, tmp_path):
    from runner.agent_slot import ISOLATED_SLOTS_ENV, POOL_ENV, START_DIR_ENV

    suite = tmp_path / "suites" / "work.json"
    suite.parent.mkdir()
    suite.write_text(json.dumps({"tasks": [{"id": str(i)} for i in range(4)]}))
    cases = tuple(SuiteCase(id=name, suite="suites/work.json", environment=kind)
                  for name, kind in [("one", "isolated"), ("two", "isolated"),
                                     ("app", "mobilegym"), ("touch", "mobilegym")])
    together = threading.Barrier(len(cases), timeout=5)
    allocations = {}

    def run(case, *, environment, shared_phones, **kwargs):
        allocations[case.id] = (Path(environment[POOL_ENV]), Path(environment[START_DIR_ENV]))
        if shared_phones:
            assert case.max_concurrency == shared_phones.count == 3
            assert ISOLATED_SLOTS_ENV not in environment
        else:
            assert case.max_concurrency == int(environment[ISOLATED_SLOTS_ENV]) == 2
        together.wait()
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "_phone_subnets", lambda cidr, count: ["reserved"] * count)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    outcomes = run_cases_module.run_cases(
        cases, run_id_prefix="test", max_agents=2, max_parallel=4, environment={
            "BENCHMARK_CI_REUSE_AGENTS": "1", "BENCHMARK_MOBILEGYM_CAPACITY": "3",
            "BENCHMARK_CI_PHONE_SUBNET": "10.253.240.0/24",
        },
    )
    assert all(outcome.ok for outcome in outcomes)
    assert allocations["one"] == allocations["two"]
    assert allocations["app"] == allocations["touch"]
    assert allocations["one"][0] != allocations["app"][0]
    assert allocations["one"][1] == allocations["app"][1]
    assert not any(path.exists() for paths in allocations.values() for path in paths)


def test_cold_start_limit_does_not_block_restarts(monkeypatch, tmp_path):
    from runner import agent_slot
    from runner.worker_slots import claim_slot

    gate = tmp_path / "starts"
    gate.mkdir()
    config = tmp_path / "base"
    config.mkdir()
    monkeypatch.setenv(agent_slot.START_DIR_ENV, str(gate))
    monkeypatch.setattr(agent_slot, "MAX_COLD_STARTS", 1)
    monkeypatch.setattr(agent_slot.AgentSlot, "_launch", lambda slot, *args: slot.container or "new")

    def start(key):
        slot = agent_slot.AgentSlot(str(tmp_path), key, None)
        return slot.start(tmp_path / "daemon.log", image="agent", config_dir=config,
                          log_path=tmp_path / "runner.log", environment_bridge_mode=False)

    warm = agent_slot.AgentSlot(str(tmp_path), "warm", None)
    warm.path.mkdir()
    warm.ready.write_text("previous")
    with ThreadPoolExecutor(max_workers=2) as workers:
        with claim_slot(gate, 1):
            cold = workers.submit(start, "cold")
            assert workers.submit(start, "warm").result(timeout=3) == "previous"
            assert not cold.done()
        assert cold.result(timeout=3) == "new"


def test_agent_network_budget_backfills_a_gap_and_releases_capacity(monkeypatch, tmp_path):
    monkeypatch.setattr(run_cases_module, "mobilegym_bridge_bind_host", lambda: "172.17.0.1")
    cases = (
        _case("device", "adb"),
        SuiteCase(id="phone", suite="suites/phone.json", environment="mobilegym", max_concurrency=2),
        SuiteCase(id="wide", suite="suites/wide.json", environment="isolated", max_concurrency=2),
        _case("narrow", "isolated"),
    )
    first_wave = threading.Barrier(2, timeout=5)
    started = []

    def run(case, **kwargs):
        if case.environment == "adb":
            return 0
        started.append((case.id, case.max_concurrency))
        if case.id != "wide":
            first_wave.wait()
        return int(case.id == "phone")

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=3, max_agents=4,
        environment={"ANDROID_SERIAL": "a,a", "BENCHMARK_MOBILEGYM_CAPACITY": "2"},
    )
    assert set(started[:2]) == {("phone", 2), ("narrow", 1)}
    assert started[2] == ("wide", 2)


@pytest.mark.parametrize("conflict", ["", "route", "docker"])
def test_phone_and_isolated_cases_can_start_together_on_a_busy_host(monkeypatch, tmp_path, conflict):
    from runner.agent_slot import SUBNETS_ENV

    cases = (
        SuiteCase(id="phone", suite="phone.json", environment="mobilegym", max_concurrency=8),
        SuiteCase(id="other", suite="other.json", environment="isolated", max_concurrency=2),
        _case("hardware", "adb"),
    )
    together = threading.Barrier(3)
    allocations = {}

    def output(command, **kwargs):
        if command[0] == "ip":
            return json.dumps([{"dst": "default"}, {"dst": "10.0.0.0/8" if conflict == "route" else "192.168.0.0/24"}])
        if "ls" in command:
            return "id"
        return json.dumps([{"Subnet": "10.253.240.16/28" if conflict == "docker" else "172.17.0.0/16"}])

    def run(case, *, environment, **kwargs):
        allocations[case.id] = (case.max_concurrency, set(environment.get(SUBNETS_ENV, "").split()))
        together.wait(timeout=5)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "mobilegym_bridge_bind_host", lambda: "172.17.0.1")
    monkeypatch.setattr(run_cases_module, "run_case", run)
    monkeypatch.setattr(subprocess, "check_output", output)
    run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=2, max_agents=10, environment={
            "BENCHMARK_MOBILEGYM_CAPACITY": "8", "ANDROID_SERIAL": "a,b",
            "BENCHMARK_CI_REUSE_AGENTS": "1", "BENCHMARK_CI_PHONE_SUBNET": "10.253.240.0/24",
        },
    )
    assert allocations["other"] == (2, set())
    phones, subnets = allocations["phone"]
    adb = allocations["hardware"][1]
    if conflict:
        assert phones == 6 and not subnets and not adb
    else:
        assert phones == len(subnets) == 8
        assert len(adb) == 2 and adb.isdisjoint(subnets)


def test_retained_phone_networks_are_removed_before_readmission(monkeypatch, tmp_path):
    import fcntl
    from runner import agent_slot
    from runner.worker_slots import worker_slot

    cases = (
        SuiteCase(id="large", suite="large.json", environment="mobilegym", max_concurrency=2),
        _case("last", "mobilegym"),
        SuiteCase(id="wide", suite="wide.json", environment="isolated", max_concurrency=2),
    )
    occupied = threading.Event()
    removed = []

    def run(case, *, environment, **kwargs):
        directory = Path(environment[agent_slot.POOL_ENV])
        if case.id == "large":
            (directory / "phone-project").mkdir()
        elif case.id == "last":
            assert occupied.wait(5)
        else:
            # Only one network fits alongside the phones. The same suite
            # may acquire a second slot as soon as the pool is removed.
            count = int(environment[agent_slot.ISOLATED_SLOTS_ENV])
            with worker_slot(directory, count):
                for index in range(count):
                    with (directory / str(index)).open("a") as slot, pytest.raises(BlockingIOError):
                        fcntl.flock(slot, fcntl.LOCK_EX | fcntl.LOCK_NB)
                occupied.set()
                with worker_slot(directory, count):
                    assert removed == ["phone-project"]
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    monkeypatch.setattr(agent_slot.webui, "stop_daemon_project", lambda name, **kw: removed.append(name))
    outcomes = run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=3, max_agents=3,
        environment={"BENCHMARK_MOBILEGYM_CAPACITY": "2", "BENCHMARK_CI_REUSE_AGENTS": "1"},
    )
    assert all(outcome.ok for outcome in outcomes)


def test_run_cases_starts_mobilegym_together_without_prepopulating_run_dirs(
    monkeypatch,
    tmp_path: Path,
) -> None:
    cases = (
        _case("isolated-first", "isolated"),
        _case("mobilegym-one", "mobilegym"),
        _case("isolated-second", "isolated"),
        _case("mobilegym-two", "mobilegym"),
    )
    started: list[str] = []
    started_lock = threading.Lock()
    first_pair_started = threading.Event()

    def fake_run_case(case, *, run_id, environment, log_path, timeout_seconds, shared_phones):
        assert (shared_phones is not None) == (case.environment == "mobilegym")
        target_run_dir = tmp_path / "runs" / run_id
        assert Path(log_path).parent != target_run_dir
        Path(log_path).parent.mkdir(parents=True, exist_ok=True)
        Path(log_path).write_text(f"log for {case.id}\n", encoding="utf-8")
        with started_lock:
            started.append(case.id)
            if len(started) == 2:
                first_pair_started.set()
        assert first_pair_started.wait(timeout=1)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", fake_run_case)
    monkeypatch.setattr(run_cases_module, "mobilegym_capacity", lambda url, key: 2)

    outcomes = run_cases_module.run_cases(
        cases,
        run_id_prefix="ci-test",
        environment={},
        max_parallel=2,
    )

    assert set(started[:2]) == {"mobilegym-one", "mobilegym-two"}
    assert [outcome.case_id for outcome in outcomes] == [case.id for case in cases]
    for outcome in outcomes:
        assert outcome.log_path == tmp_path / "runs" / outcome.run_id / "ci-case.log"
        assert outcome.log_path.read_text(encoding="utf-8") == (
            f"log for {outcome.case_id}\n"
        )


def test_task_can_borrow_a_phone_before_the_other_case_finishes(tmp_path):
    from runner.worker_slots import worker_slot

    released = []
    waiting = threading.Event()
    acquired = threading.Event()

    def lease(task):
        return worker_slot(tmp_path, 2, task, released.append)

    def borrower():
        waiting.set()
        with lease("case-b:task"):
            acquired.set()

    with ThreadPoolExecutor(max_workers=1) as workers:
        with lease("case-a:slow"):
            with lease("case-a:fast"):
                future = workers.submit(borrower)
                assert waiting.wait(2)
                assert not acquired.wait(0.1)
            assert acquired.wait(2)
            future.result(timeout=2)
            assert released == ["case-a:fast", "case-b:task"]
    assert released[-1] == "case-a:slow"


def test_crashed_worker_releases_its_phone_before_reuse(tmp_path):
    from runner.worker_slots import worker_slot

    # A killed runner cannot execute its finally blocks.
    code = """
from runner.worker_slots import worker_slot
import os, sys
from pathlib import Path
with worker_slot(Path(sys.argv[1]), 1, 'abandoned', print):
    os._exit(42)
"""
    result = subprocess.run([sys.executable, "-B", "-c", code, str(tmp_path)],
                            cwd=run_case_module.BENCHMARK_ROOT, timeout=10)
    assert result.returncode == 42
    released = []
    with worker_slot(tmp_path, 1, "next", released.append):
        assert released == ["abandoned"]
    assert released == ["abandoned", "next"]


def test_failed_route_cleanup_is_retried_before_a_different_case_can_start(tmp_path):
    from runner.worker_slots import worker_slot
    from runner.reset import ResetError

    attempts = []

    def release(route):
        attempts.append(route)
        if route == "old" and len(attempts) <= 2:
            raise ResetError("bridge unavailable")

    with worker_slot(tmp_path, 2, "old", release):
        pass
    with worker_slot(tmp_path, 2, "other", release):
        # The old marker survived both failures, and only the other slot is in use.
        assert (tmp_path / "0").read_text() == "old"
        assert (tmp_path / "1").read_text() == "other"
    with worker_slot(tmp_path, 1, "new", release):
        assert attempts == ["old", "old", "other", "old"]
    assert attempts[-1] == "new" and not (tmp_path / "0").read_text()


@pytest.mark.parametrize("capacity", [9, 10])
def test_mobilegym_starts_larger_cases_first_and_keeps_other_workers_busy(monkeypatch, tmp_path, capacity):
    suite = tmp_path / "suites" / "phone.json"
    suite.parent.mkdir()
    tasks = [{"id": str(i)} for i in range(8)]
    suite.write_text(json.dumps({"tasks": tasks}))

    def phone(name, count, limit):
        return SuiteCase(id=name, suite="suites/phone.json", environment="mobilegym",
                         task_ids=[str(i) for i in range(count)], max_concurrency=limit)

    cases = (
        phone("small", 1, 3), phone("medium", 4, 3), _case("other", "isolated"),
        phone("large", 8, 3), phone("next", 6, 4),
    )
    # Even when every large case can use all of its runnable attempts,
    # the last network must remain available to the isolated case.
    first_wave = threading.Barrier(4)
    allocations = {}

    def run(case, **kwargs):
        allocations[case.id] = case.max_concurrency
        if case.id == "small":
            assert len(allocations) == 5
        else:
            first_wave.wait(timeout=5)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    outcomes = run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=4, max_agents=capacity + 1,
        environment={"BENCHMARK_MOBILEGYM_CAPACITY": str(capacity)},
    )
    assert allocations == {"large": 8, "next": 6, "medium": 4, "small": 1, "other": 1}
    assert [outcome.case_id for outcome in outcomes] == [case.id for case in cases]


@pytest.mark.parametrize("override,expected", [
    ("", {"repeated": 3, "pair": 2}),
    ("1", {"pair": 2, "repeated": 1}),
])
def test_mobilegym_caps_workers_by_runnable_attempts(monkeypatch, tmp_path, override, expected):
    suite = tmp_path / "suites" / "phone.json"
    suite.parent.mkdir()
    suite.write_text(json.dumps({"tasks": [
        {"id": "a"}, {"id": "b"}, {"id": "c", "repeats": 3},
        {"id": "ios", "platforms": ["ios"]},
    ]}))
    cases = tuple(
        SuiteCase(id=name, suite="suites/phone.json", environment="mobilegym",
                  target_platform="android", task_ids=ids, max_concurrency=3)
        for name, ids in [("pair", ["a", "b"]), ("repeated", ["c", "ios"])]
    )
    both_running = threading.Barrier(2)
    counts = {}

    def run(case, **kwargs):
        counts[case.id] = case.max_concurrency
        assert kwargs["shared_phones"].count == min(sum(expected.values()), 4)
        both_running.wait(timeout=5)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=2,
        environment={"BENCHMARK_MOBILEGYM_CAPACITY": "4", "BENCHMARK_REPEATS": override},
    )
    assert counts == expected


@pytest.mark.parametrize("failure", ["launch", "mixed_version"])
def test_mobilegym_partial_pool_survives_failed_case_and_closes_once(monkeypatch, tmp_path, failure):
    cases = tuple(SuiteCase(id=str(i), suite="suites/test.json", environment="mobilegym",
                            max_concurrency=3) for i in range(2))
    started, stopped, preflight = [], [], []
    url = "http://127.0.0.1:1234"
    health = {"bridge_type": "mobilegym", "concurrent": 1}
    proc = object()
    monkeypatch.setattr(run_case_module, "start_remote_bridge",
                        lambda **kwargs: (started.append(kwargs["parallel_envs"]) or proc, url))
    monkeypatch.setattr(run_case_module, "stop_remote_bridge", stopped.append)
    monkeypatch.setattr(run_case_module, "read_environment_health", lambda endpoint: health)
    monkeypatch.setattr(run_case_module, "preflight_mobilegym_environment",
                        lambda endpoint, **kwargs: preflight.append(endpoint))
    sharing = threading.Barrier(2, timeout=3)
    paths = []
    attempts = {"0": 0, "1": 0}

    def run(case, **kwargs):
        assert case.max_concurrency == 2
        endpoint, path = kwargs["shared_phones"].start(kwargs["environment"])
        assert endpoint == url and Path(path).is_dir()
        paths.append(path)
        attempts[case.id] += 1
        assert not stopped
        if attempts[case.id] == 1:
            sharing.wait()
        if case.id == "1" or attempts[case.id] == 2:
            return 0
        if failure == "launch":
            raise RuntimeError("failed to start")
        run_dir = tmp_path / "runs" / kwargs["run_id"]
        run_dir.mkdir(parents=True)
        (run_dir / "manifest.json").write_text(json.dumps({
            "totals": {"tasks": 2, "passed": 2, "failed": 0, "skipped": 0},
        }))
        (run_dir / "results.jsonl").write_text("".join(
            json.dumps({"task_id": task, "attempt": 1, "status": "passed",
                        "metrics": {"mobilegym_commit": commit}}) + "\n"
            for task, commit in (("a", "abc"), ("b", "def"))
        ))
        return 1

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    results = run_cases_module.run_cases(cases, run_id_prefix="test", max_parallel=2,
                                         environment={"BENCHMARK_MOBILEGYM_CAPACITY": "2"})
    assert started == [2] and stopped == [proc] and preflight == [url]
    assert len(set(paths)) == 1 and not Path(paths[0]).exists()
    if failure == "mixed_version":
        assert attempts == {"0": 2, "1": 1}
        assert results[0].retry_reason == "mobilegym_version_mixed"
        assert all(result.ok for result in results)
    else:
        assert attempts == {"0": 1, "1": 1}
        assert not results[0].ok and results[1].ok


def test_short_cases_time_out_without_cancelling_shared_startup(monkeypatch, tmp_path):
    pool = run_case_module.SharedPhones(1, tmp_path / "bridge.log")
    entered, resume = threading.Event(), threading.Event()
    stopped = []

    def preflight(*args, **kwargs):
        entered.set()
        assert resume.wait(5)

    monkeypatch.setattr(run_case_module, "start_remote_bridge", lambda **kwargs: ("proc", "http://bridge"))
    monkeypatch.setattr(run_case_module, "stop_remote_bridge", stopped.append)
    monkeypatch.setattr(run_case_module, "read_environment_health",
                        lambda url: {"bridge_type": "mobilegym", "concurrent": 1})
    monkeypatch.setattr(run_case_module, "preflight_mobilegym_environment", preflight)
    monkeypatch.setattr(run_case_module.subprocess, "Popen", lambda *a, **kw: pytest.fail("expired case started"))

    def short_case():
        run_case_module.run_case(_case("short", "mobilegym"), run_id="short", environment={},
                                 shared_phones=pool, timeout_seconds=0.1)

    try:
        with ThreadPoolExecutor(max_workers=2) as workers:
            first = workers.submit(short_case)
            try:
                assert entered.wait(2)
                second = workers.submit(short_case)
                for case in (first, second):
                    with pytest.raises(run_case_module.SharedPhoneSetupError, match="deadline"):
                        case.result(timeout=1)
                assert not stopped
            finally:
                resume.set()
        url, directory = pool.start({}, deadline=time.monotonic() + 2)
        assert url == "http://bridge" and Path(directory).is_dir()
    finally:
        pool.close()
    assert stopped == ["proc"]


def test_shared_preflight_failure_releases_phones_and_keeps_independent_cases(monkeypatch, tmp_path):
    started, stopped, reports = [], [], []

    def start(**kwargs):
        started.append(kwargs["parallel_envs"])
        return "proc", "http://127.0.0.1:1234"

    def fail(*args, **kwargs):
        raise RuntimeError("reset failed")

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_case_module, "start_remote_bridge", start)
    monkeypatch.setattr(run_case_module, "stop_remote_bridge", stopped.append)
    monkeypatch.setattr(run_case_module, "_stop_daemon_projects_by_run_id", lambda _: None)
    monkeypatch.setattr(run_case_module, "read_environment_health",
                        lambda url: {"bridge_type": "mobilegym", "concurrent": 2})
    monkeypatch.setattr(run_case_module, "preflight_mobilegym_environment", fail)
    monkeypatch.setattr(run_cases_module, "_record_setup_failure",
                        lambda case, *args: reports.append(case.id) or tmp_path / case.id)

    def run(case, **kwargs):
        if case.environment == "isolated":
            return 0
        return run_case_module.run_case(case, **kwargs)

    monkeypatch.setattr(run_cases_module, "run_case", run)
    results = run_cases_module.run_cases(
        (_case("a", "mobilegym"), _case("b", "mobilegym"), _case("c", "isolated")),
        run_id_prefix="ci-test", max_parallel=3, environment={"BENCHMARK_MOBILEGYM_CAPACITY": "2"},
    )
    assert started == [2] and stopped == ["proc"]
    assert sorted(reports) == ["a", "b"]
    assert [outcome.ok for outcome in results] == [False, False, True]


def test_run_cases_emits_an_annotation_for_an_interrupted_run(
    monkeypatch,
    tmp_path: Path,
    capsys,
) -> None:
    case = _case("interrupted", "isolated")

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", lambda *args, **kwargs: 1)

    outcomes = run_cases_module.run_cases(
        (case,),
        run_id_prefix="ci-test",
        environment={},
        max_parallel=1,
    )

    assert outcomes[0].error_summary == "manifest_missing, runner_exit=1"
    assert (
        "::error title=Benchmark case interrupted::manifest_missing, runner_exit=1"
        in capsys.readouterr().out
    )


@pytest.mark.parametrize("environment,settings,failure", [
    ("adb", {"AIDENBRIDGE_READY": "0"}, "aidenbridge_setup_failed"),
    ("adb", {"AIDENBRIDGE_READY": "1"}, None),
    ("adb", {}, None),
    ("mobilegym", {}, "mobilegym_setup_failed"),
    ("mobilegym", {"BENCHMARK_MOBILEGYM_CAPACITY": "0"}, "mobilegym_setup_failed"),
    ("mobilegym", {"AIDENBRIDGE_READY": "0", "BENCHMARK_MOBILEGYM_CAPACITY": "1"}, None),
])
def test_setup_failure_loses_only_affected_cases(monkeypatch, tmp_path, environment, settings, failure):
    bridge = SuiteCase(id="bridge", suite="suites/bridge.json", environment=environment,
                       target_platform="android", android_phone_bridge=environment == "adb")
    suite_path = tmp_path / bridge.suite
    suite_path.parent.mkdir(parents=True)
    suite_path.write_text(json.dumps({"name": "bridge", "tasks": [
        {"id": "selected", "category": "single_step", "prompt": "Act", "description_for_judge": "Act",
         "rubric": [{"id": "done", "check": "Action completed"}]},
        {"id": "unselected", "category": "single_step", "prompt": "Act", "description_for_judge": "Act",
         "rubric": [{"id": "done", "check": "Action completed"}]},
    ]}))
    bridge = SuiteCase(**{**bridge.matrix_entry(), "task_ids": ["selected"]})
    started: list[str] = []
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", lambda case, **kwargs: started.append(case.id) or 0)

    outcomes = run_cases_module.run_cases(
        (bridge, _case("plain-adb", "adb"), _case("memory", "isolated")),
        run_id_prefix="ci-test",
        environment={"BENCHMARK_REPEATS": "2", **settings},
        max_parallel=1,
    )

    by_id = {outcome.case_id: outcome for outcome in outcomes}
    if failure:
        assert sorted(started) == ["memory", "plain-adb"]
        assert not by_id["bridge"].ok and by_id["bridge"].error_summary == failure
        from ci.fetch_langfuse_history import _read_local_runs
        from ci.generate_dashboard import _group_into_runs
        from ci.weekly_report import _totals
        from runner.langfuse_reporter import _load_run_artifacts, _experiment_metadata, _run_scores
        run_dir = tmp_path / "runs" / by_id["bridge"].run_id
        artifacts = _load_run_artifacts(run_dir)
        assert [(row["task_id"], row["attempt"]) for row in artifacts.results] == [
            ("selected", 1), ("selected", 2)]
        assert all(row["status"] == "skipped" and row["metrics"]["agent_eligible"] is False
                   and row["metrics"]["failure_class"] == "environment" for row in artifacts.results)
        expected = "adb_aidenbridge" if environment == "adb" else "mobilegym"
        assert _experiment_metadata(artifacts)["execution_environment"] == expected
        assert {s["name"]: s["value"] for s in _run_scores(artifacts.metrics["aggregate"])}[
            "coverage.agent_eligible_attempts"] == 0
        warnings = []
        records = _read_local_runs(tmp_path / "runs", "ci-test", None, warnings)
        assert len(records) == 1
        assert records[0]["missing_metrics"]
        healthy = {**records[0], "run_id": "healthy", "missing_metrics": [],
                   "eligible_tasks": 1, "passed": 1, "pass_at_1": 1.0}
        records[0]["workflow_run_id"] = healthy["workflow_run_id"] = "123"
        run, = _group_into_runs([healthy, records[0]])
        assert run["metrics_complete"] is False and run["pass_at_1"] is None
        weekly = _totals([healthy, records[0]])
        assert weekly["pass_at_1"] == 1.0
        assert weekly["coverage"] == 0.5
    else:
        assert sorted(started) == ["bridge", "memory", "plain-adb"]
    assert by_id["plain-adb"].ok and by_id["memory"].ok


@pytest.mark.parametrize("failure", ["timeout", "unauthorized"])
def test_mobilegym_outage_fails_batch_and_retry_rechecks_capacity(monkeypatch, tmp_path, failure):
    phone = _case("phone", "mobilegym")
    independent = _case("independent", "isolated")
    started = []
    probes = []
    recovered = False
    monkeypatch.setattr("ci.prepare_images.time.sleep", lambda _: None)

    def get(url, **kwargs):
        probes.append(url)
        if not recovered:
            if failure == "timeout":
                raise httpx.ConnectTimeout("unreachable")
            return httpx.Response(401, request=httpx.Request("GET", url))
        return httpx.Response(200, json={"available": 0, "capacity": 1}, request=httpx.Request("GET", url))

    def run(prefix, *cases):
        matrix = {"include": [case.matrix_entry() for case in cases]}
        return run_cases_module.cli(["--matrix-json", json.dumps(matrix), "--run-id-prefix", prefix])

    monkeypatch.setattr(httpx, "get", get)
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", lambda case, **kw: started.append(case.id) or 0)
    monkeypatch.setattr(run_cases_module, "_record_setup_failure", lambda *args: tmp_path / "log")
    monkeypatch.delenv("BENCHMARK_MOBILEGYM_CAPACITY", raising=False)
    monkeypatch.delenv("GITHUB_STEP_SUMMARY", raising=False)
    monkeypatch.setenv("MOBILEGYM_PHONE_API_URL", "https://example.org")
    monkeypatch.setenv("MOBILEGYM_API_KEY", "service-key")
    assert run("first", phone, independent) == 1
    assert started == ["independent"]
    if failure == "timeout":
        assert len(probes) > 1
    else:
        assert len(probes) == 1  # Bad credentials cannot recover on a transport retry.
    recovered = True
    probes.clear()
    assert run("retry", phone) == 0
    assert started == ["independent", "phone"]
    assert run("isolated", independent) == 0
    assert len(probes) == 1


@pytest.mark.parametrize("gate,retry_mixed", [(False, False), (False, True), (True, False), (True, True)])
def test_mixed_mobilegym_run_retries_the_whole_case_and_only_publishes_clean_results(
    monkeypatch, tmp_path, gate, retry_mixed,
):
    from ci.gate_verdict import judge, retry_matrix, summary_markdown
    from ci.publish_langfuse import find_manifests

    case = SuiteCase(id="phone", suite="suites/phone.json", environment="mobilegym", task_ids=["a", "b"])
    started = []
    published = []
    runs = tmp_path / "runs"
    summary = tmp_path / "summary.md"

    def run(selected, *, run_id, environment, log_path, timeout_seconds, shared_phones):
        assert shared_phones is None
        started.append(selected.task_ids)
        assert 0 < timeout_seconds <= case.timeout_minutes * 60
        run_dir = runs / run_id
        run_dir.mkdir(parents=True)
        log_path.parent.mkdir(parents=True, exist_ok=True)
        log_path.write_text(f"case {len(started)}")
        bridge_log = runs / "cli-services" / f"mobilegym-{run_id}" / "mobilegym-env.log"
        bridge_log.parent.mkdir(parents=True, exist_ok=True)
        with bridge_log.open("a") as stream:
            stream.write(f"bridge {len(started)}")
        mixed = len(started) == 1 or retry_mixed
        versions = ["abc", "def"] if mixed else ["def", "def"]
        rows = [
            {"task_id": task_id, "attempt": 1, "status": "passed", "metrics": {"mobilegym_commit": version}}
            for task_id, version in zip(selected.task_ids, versions)
        ]
        (run_dir / "results.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows))
        manifest = run_dir / "manifest.json"
        manifest.write_text(json.dumps({"totals": {"tasks": 2, "passed": 2, "failed": 0, "skipped": 0}}))
        for name in ("metrics.json", "summary.md", "report.html"):
            (run_dir / name).write_text("generated")
        return run_case_module._effective_exit_code(0, manifest)

    def publish(run_dir, **kwargs):
        published.append(run_dir)
        assert run_case_module._incomplete_run_reasons(0, run_dir / "manifest.json") == []
        return SimpleNamespace(ok=True)

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    monkeypatch.setattr(run_cases_module, "publish_run", publish)
    monkeypatch.setenv("BENCHMARK_MOBILEGYM_CAPACITY", "2")
    monkeypatch.setenv("GATE", "1" if gate else "0")
    monkeypatch.setenv("GITHUB_STEP_SUMMARY", str(summary))

    def batch(prefix, matrix):
        return run_cases_module.cli([
            "--matrix-json", json.dumps(matrix), "--run-id-prefix", prefix,
            *([] if gate else ["--publish-langfuse"]),
        ])

    code = batch("ci-test", {"include": [case.matrix_entry()]})
    assert "mobilegym_version_mixed" in summary.read_text()
    if gate:
        assert code == 1 and len(started) == 1
        first = judge((case,), runs_dir=runs, run_id_prefixes=["ci-test"])
        assert all(v.blocking for v in first)
        assert "mobilegym_version_mixed" in summary_markdown(first, final=False)
        code = batch("ci-test-retry", retry_matrix((case,), first))
        final = judge((case,), runs_dir=runs, run_id_prefixes=["ci-test", "ci-test-retry"])
        assert all(v.blocking == retry_mixed for v in final)
        assert not any(v.flaky for v in final)
        assert not published
    else:
        assert published == ([] if retry_mixed else [runs / "ci-test-phone"])
        assert find_manifests(runs, "ci-test") == published
        for attempt in range(1, 3 if retry_mixed else 2):
            archive = runs / f"mixed-ci-test-phone-{attempt}"
            assert (archive / "ci-case.log").read_text() == f"case {attempt}"
            assert (archive / "mobilegym-env.log").read_text() == f"bridge {attempt}"
            assert run_case_module._incomplete_run_reasons(0, archive / "manifest.json") == [
                "mobilegym_version_mixed"
            ]
        if not retry_mixed:
            assert (runs / "cli-services/mobilegym-ci-test-phone/mobilegym-env.log").read_text() == "bridge 2"
    assert code == int(retry_mixed)
    assert started == [["a", "b"], ["a", "b"]]


def test_setup_report_failure_does_not_abort_independent_cases(monkeypatch, tmp_path):
    bridge = SuiteCase(id="broken", suite="broken.json", environment="adb",
                       android_phone_bridge=True)
    (tmp_path / bridge.suite).write_text(json.dumps({"tasks": [
        {"id": "broken", "category": []},
    ]}))
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    started = []
    monkeypatch.setattr(run_cases_module, "run_case",
                        lambda case, **kwargs: started.append(case.id) or 0)
    outcomes = run_cases_module.run_cases(
        (bridge, _case("memory", "isolated")), run_id_prefix="ci-test",
        environment={"AIDENBRIDGE_READY": "0"}, max_parallel=1,
    )
    assert started == ["memory"]
    assert not outcomes[0].ok
    assert outcomes[0].error_summary == "aidenbridge_setup_failed, setup_report_failed"
    assert outcomes[1].ok


@pytest.mark.parametrize("bridge_enabled, pooled", [(False, False), (True, False), (True, True)])
@pytest.mark.parametrize("cleanup_fails", [False, True])
def test_run_case_terminates_the_runner_process_group_on_timeout(
    monkeypatch,
    tmp_path: Path,
    bridge_enabled: bool,
    pooled: bool,
    cleanup_fails: bool,
) -> None:
    case = SuiteCase(
        id="timeout", suite="suites/timeout.json",
        environment="adb" if bridge_enabled else "isolated",
        android_phone_bridge=bridge_enabled,
    )
    captured: dict[str, object] = {}
    cleanup_events = []

    def remove_network(serial):
        assert captured.get("terminated") is not None
        cleanup_events.append(("network", serial))
        if cleanup_fails:
            raise RuntimeError("emulator unavailable")

    monkeypatch.setattr(run_case_module, "remove_board_network", remove_network)
    monkeypatch.setattr(run_case_module, "_environment_url", lambda *args, **kwargs: ("", {"pid": 0}))
    monkeypatch.setattr(run_case_module, "_stop_service", lambda service: cleanup_events.append("service"))
    worker_dir = tmp_path / "runs" / "ci-timeout" / "workers" / "worker-token"
    worker_dir.mkdir(parents=True)

    class FakeProcess:
        pid = 4321

        def wait(self, timeout=None):
            raise subprocess.TimeoutExpired(["runner"], timeout)

    def fake_popen(command, **kwargs):
        captured["command"] = command
        captured["kwargs"] = kwargs
        return FakeProcess()

    def fake_terminate(process):
        captured["terminated"] = process

    monkeypatch.setattr(run_case_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_case_module.subprocess, "Popen", fake_popen)
    monkeypatch.setattr(
        run_case_module.subprocess,
        "run",
        lambda command, **kwargs: captured.setdefault("cleanup_command", command)
        or subprocess.CompletedProcess(command, 0),
    )
    monkeypatch.setattr(
        run_case_module,
        "terminate_process_tree",
        fake_terminate,
        raising=False,
    )

    returncode = run_case_module.run_case(
        case,
        run_id="ci-timeout",
        environment={"ANDROID_SERIAL": "a,b" if pooled else "emulator-5554"},
        adb_pool_dir=str(tmp_path) if pooled else None,
        log_path=tmp_path / "case.log",
        timeout_seconds=1,
    )

    assert returncode == 1
    assert captured["kwargs"]["start_new_session"] is True
    assert captured["terminated"] is not None
    if pooled:
        assert not cleanup_events  # A sibling can still be using either device.
        assert "--adb-pool-phone-bridge" in captured["command"]
        assert "--android-phone-bridge-serial" not in captured["command"]
    else:
        assert cleanup_events == (
            [("network", "emulator-5554"), "service"] if bridge_enabled else ["service"]
        )
    assert captured["cleanup_command"] == [
        "docker",
        "compose",
        "-f",
        str(tmp_path / "docker" / "docker-compose.agent-daemon.yml"),
        "-p",
        "aico-benchmark-agent-ci-timeout-worker-token",
        "down",
        "--volumes",
        "--remove-orphans",
    ]


def test_run_json_terminates_environment_startup_process_group_on_timeout(
    monkeypatch,
) -> None:
    captured: dict[str, object] = {}

    class FakeProcess:
        pid = 4321
        returncode = None

        def communicate(self, timeout=None):
            captured["timeout"] = timeout
            raise subprocess.TimeoutExpired(["runner", "start-mobilegym-env"], timeout)

    def fake_popen(command, **kwargs):
        captured["command"] = command
        captured["kwargs"] = kwargs
        return FakeProcess()

    def fake_terminate(process):
        captured["terminated"] = process

    monkeypatch.setattr(run_case_module.subprocess, "Popen", fake_popen)
    monkeypatch.setattr(run_case_module, "terminate_process_tree", fake_terminate)

    with pytest.raises(subprocess.TimeoutExpired):
        run_case_module._run_json(
            ["runner", "start-mobilegym-env"],
            environment={},
            timeout_seconds=1,
        )

    assert captured["timeout"] == 1
    assert captured["kwargs"]["start_new_session"] is True
    assert captured["terminated"] is not None


def test_adb_suites_reuse_devices_before_a_sibling_finishes(monkeypatch, tmp_path):
    cases = (_case("slow", "adb"), _case("bridge", "adb"), _case("memory", "isolated"))
    everyone_started = threading.Barrier(len(cases), timeout=5)
    both_busy = threading.Event()
    reused = threading.Event()
    leased = {}
    inspections = iter([subprocess.TimeoutExpired("docker", 5), "172.19.0.1"])

    def inspect():
        result = next(inspections)
        if isinstance(result, Exception):
            raise result
        return result

    monkeypatch.setattr(run_cases_module, "mobilegym_bridge_bind_host", inspect)

    def fake_run_case(case, *, environment, adb_pool_dir=None, **kwargs):
        everyone_started.wait()
        if case.environment != "adb":
            assert adb_pool_dir is None
            assert "AICO_MOBILEGYM_BRIDGE_BIND_HOST" not in environment
            return 0
        assert environment["AICO_MOBILEGYM_BRIDGE_BIND_HOST"] == "172.19.0.1"
        pool = AndroidPool(Path(adb_pool_dir), android_serials(environment))
        if case.id == "slow":
            with pool.lease("long") as leased["long"]:
                with pool.lease("short") as leased["short"]:
                    both_busy.set()
                assert reused.wait(timeout=5)
        else:
            assert both_busy.wait(timeout=5)
            with pool.lease("next") as leased["next"]:
                reused.set()
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", fake_run_case)
    outcomes = run_cases_module.run_cases(
        cases, run_id_prefix="ci-test", environment={"ANDROID_SERIAL": "a, a, b"}, max_parallel=1,
    )
    assert all(outcome.ok for outcome in outcomes)
    assert leased["long"] != leased["short"] == leased["next"]


def test_android_preparation_overlaps_containers_and_filters_unhealthy_devices(monkeypatch, tmp_path):
    monkeypatch.setattr(run_cases_module, "mobilegym_bridge_bind_host", lambda: "172.17.0.1")
    bridge = SuiteCase(id="bridge", suite="suites/bridge.json", environment="adb",
                       target_platform="android", android_phone_bridge=True)
    started = threading.Event()
    first_task = threading.Event()
    checked = set()
    screenshots = {}
    retries = []

    def ethernet(serial):
        assert started.wait(3)
        if serial == "native":
            raise RuntimeError("Ethernet unavailable")
        return True

    def restart(serial):
        retries.append(serial)

    class Device:
        def __init__(self, serial):
            self.serial = serial

        def check_device(self):
            pass

        def keyevent(self, key):
            if self.serial == "stuck":
                raise adb_pool.ADBCommandError("input timeout")

        def dump_window_xml(self):
            if self.serial == "black":
                # A slow device cannot block a ready peer from running tasks.
                assert first_task.wait(3)
            checked.add(self.serial)

        def screenshot_jpeg(self):
            screenshots[self.serial] = screenshots.get(self.serial, 0) + 1
            black = (self.serial == "black" or screenshots[self.serial] == 1
                     or (self.serial == "recover" and self.serial not in retries))
            buffer = io.BytesIO()
            Image.new("RGB", (8, 8), "black" if black else "white").save(buffer, "JPEG")
            return buffer.getvalue(), 8, 8

    def run_case(case, *, environment, adb_pool_dir=None, **kwargs):
        if case.environment == "isolated":
            started.set()
            return 0
        pool = AndroidPool(Path(adb_pool_dir), android_serials(environment))
        with pool.lease(case.id, phone_bridge=True) as serial:
            assert serial == "recover"
            first_task.set()
        return 0

    monkeypatch.setattr(adb_pool, "time", SimpleNamespace(monotonic=time.monotonic, sleep=lambda _: None))
    monkeypatch.setattr(adb_pool, "ADBAndroidDevice", Device)
    monkeypatch.setattr(adb_pool, "ensure_emulator_ethernet", ethernet)
    monkeypatch.setattr(adb_pool, "restart_ethernet_framework", restart)
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run_case)
    outcomes = run_cases_module.run_cases(
        (bridge, _case("memory", "isolated")), run_id_prefix="ci-test",
        environment={"ANDROID_SERIAL": "black,recover,stuck,native", "BENCHMARK_ADB_POOL_DIR": str(tmp_path)},
    )
    assert all(outcome.ok for outcome in outcomes)
    assert checked == {"black", "native", "recover"}
    assert sorted(retries) == ["black", "recover", "stuck"]
    with AndroidPool(tmp_path, ["black", "stuck", "native"]).lease("next") as serial:
        assert serial == "native"


def test_interrupted_adb_worker_does_not_return_a_dirty_device(tmp_path):
    # os._exit drops the process lock without running context-manager cleanup.
    child = subprocess.run([sys.executable, "-c", """
import os, sys
from pathlib import Path
from runner.adb_pool import AndroidPool
with AndroidPool(Path(sys.argv[1]), ["a"]).lease("crash"):
    os._exit(23)
""", str(tmp_path)], timeout=10)
    assert child.returncode == 23
    pool = AndroidPool(tmp_path, ["a", "b"])
    with pytest.raises(BridgeStartupError):
        with pool.lease("bridge", phone_bridge=True) as serial:
            assert serial == "b"
            raise BridgeStartupError("cold start failed")
    with pytest.raises(RuntimeError, match="quarantined"):
        with pool.lease("another bridge", phone_bridge=True):
            pytest.fail("no device can run a Bridge task")
    # A cleanly disconnected device still serves native tasks.
    with pytest.raises(ValueError, match="cleanup"):
        with pool.lease("next") as serial:
            assert serial == "b"
            raise ValueError("cleanup failed")
    with pytest.raises(RuntimeError, match="quarantined"):
        with pool.lease("last"):
            pytest.fail("no clean devices remain")


def test_each_run_is_published_as_soon_as_its_case_finishes(monkeypatch, tmp_path):
    slow_may_finish = threading.Event()
    published: list[str] = []

    def fake_run_case(case, *, run_id, environment, log_path, timeout_seconds, shared_phones):
        assert shared_phones is None
        if case.id == "slow":
            # The fast case's run is published while this case still runs.
            assert slow_may_finish.wait(timeout=2)
        run_dir = tmp_path / "runs" / run_id
        run_dir.mkdir(parents=True)
        if case.id != "no-manifest":
            (run_dir / "manifest.json").write_text("{}", encoding="utf-8")
        return 0

    def fake_publish_run(run_dir, **kwargs):
        published.append(run_dir.name)
        slow_may_finish.set()
        return SimpleNamespace(ok=True)

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", fake_run_case)
    monkeypatch.setattr(run_cases_module, "publish_run", fake_publish_run)

    run_cases_module.run_cases(
        (_case("slow", "isolated"), _case("fast", "isolated"), _case("no-manifest", "isolated")),
        run_id_prefix="ci-test", environment={}, max_parallel=3, publish_max_parallel=2,
    )

    assert published == ["ci-test-fast", "ci-test-slow"]


def test_existing_mixed_run_cannot_pass_gate_or_publish_on_setup_failure(tmp_path, monkeypatch):
    from ci.gate_verdict import judge

    case = SuiteCase(id="phone", suite="suites/phone.json", environment="mobilegym", task_ids=["task"])
    runs = tmp_path / "runs"
    old = runs / "ci-test-phone"
    old.mkdir(parents=True)
    (old / "manifest.json").write_text(json.dumps({"mobilegym_commit": "abc, def"}))
    (old / "results.jsonl").write_text(json.dumps({
        "task_id": "task", "status": "passed", "metrics": {"mobilegym_commit": "abc"},
    }))
    published = []
    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "publish_run", lambda path, **kw: published.append(path))
    monkeypatch.setattr(run_cases_module, "_record_setup_failure",
                        lambda *args: old.mkdir(exist_ok=False))
    outcomes = run_cases_module.run_cases(
        (case,), run_id_prefix="ci-test", environment={"BENCHMARK_MOBILEGYM_CAPACITY": "0"},
        max_parallel=1, publish_max_parallel=1,
    )
    assert "setup_report_failed" in outcomes[0].error_summary
    assert not published
    verdict, = judge((case,), runs_dir=runs, run_id_prefixes=["ci-test"])
    assert verdict.blocking and verdict.statuses == ("mobilegym_version_mixed",)
