from __future__ import annotations

import json
import subprocess
import sys
import threading
from types import SimpleNamespace
from pathlib import Path

import httpx
import pytest

from ci import run_case as run_case_module
from ci import run_cases as run_cases_module
from ci.plan import SuiteCase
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

    def fake_run_case(case, *, run_id, environment, log_path, timeout_seconds):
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


def test_agent_network_budget_backfills_a_gap_and_releases_capacity(monkeypatch, tmp_path):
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


def test_mobilegym_cases_start_with_remaining_slots(monkeypatch, tmp_path):
    cases = tuple(SuiteCase(id=str(i), suite="suites/test.json", environment="mobilegym",
                            max_concurrency=3) for i in range(2))
    both_running = threading.Barrier(2)
    counts = {}

    def run(case, **kwargs):
        counts[case.id] = case.max_concurrency
        both_running.wait(timeout=5)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    results = run_cases_module.run_cases(cases, run_id_prefix="test", max_parallel=2,
                                         environment={"BENCHMARK_MOBILEGYM_CAPACITY": "5"})
    assert counts == {"0": 3, "1": 2}
    assert all(result.ok for result in results)


def test_mobilegym_reserves_larger_cases_first_and_keeps_other_workers_busy(monkeypatch, tmp_path):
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
    # The three largest cases fill the phones. A worker waiting for the
    # small case would prevent the independent case from reaching the barrier.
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
        cases, run_id_prefix="test", max_parallel=4,
        environment={"BENCHMARK_MOBILEGYM_CAPACITY": "10"},
    )
    assert allocations == {"large": 3, "next": 4, "medium": 3, "small": 1, "other": 1}
    assert [outcome.case_id for outcome in outcomes] == [case.id for case in cases]


@pytest.mark.parametrize("override,expected", [
    ("", {"repeated": 3, "pair": 1}),
    ("1", {"pair": 2, "repeated": 1}),
])
def test_mobilegym_counts_runnable_attempts_for_partial_allocation(monkeypatch, tmp_path, override, expected):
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
        both_running.wait(timeout=5)
        return 0

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    run_cases_module.run_cases(
        cases, run_id_prefix="test", max_parallel=2,
        environment={"BENCHMARK_MOBILEGYM_CAPACITY": "4", "BENCHMARK_REPEATS": override},
    )
    assert counts == expected


def test_mobilegym_cases_release_slots_on_failure(monkeypatch, tmp_path):
    cases = tuple(SuiteCase(id=str(i), suite="suites/test.json", environment="mobilegym",
                            max_concurrency=3) for i in range(2))
    active = threading.Lock()
    started = []

    def run(case, **kwargs):
        assert case.max_concurrency == 2
        assert active.acquire(blocking=False)
        try:
            started.append(case.id)
            if len(started) == 1:
                raise RuntimeError("failed to start")
            return 0
        finally:
            active.release()

    monkeypatch.setattr(run_cases_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_cases_module, "run_case", run)
    results = run_cases_module.run_cases(cases, run_id_prefix="test", max_parallel=2,
                                         environment={"BENCHMARK_MOBILEGYM_CAPACITY": "2"})
    assert sorted(started) == ["0", "1"]
    assert sum(result.ok for result in results) == 1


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

    def run(selected, *, run_id, environment, log_path, timeout_seconds):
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

    def fake_run_case(case, *, environment, adb_pool_dir=None, **kwargs):
        everyone_started.wait()
        if case.environment != "adb":
            assert adb_pool_dir is None
            return 0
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

    def fake_run_case(case, *, run_id, environment, log_path, timeout_seconds):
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
