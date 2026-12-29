import json
import re
from pathlib import Path

import pytest

from ci import run_case as run_case_module
from ci.plan import Catalog, CatalogError, SuiteCase, load_catalog, load_gate, select_cases
from ci.run_case import (
    _effective_exit_code,
    _incomplete_run_reasons,
    _environment_url,
    _images_prepared,
    _runtime_environment,
)


def _write_generated_reports(run_dir: Path) -> None:
    (run_dir / "metrics.json").write_text("{}", encoding="utf-8")
    (run_dir / "summary.md").write_text("# Summary\n", encoding="utf-8")
    (run_dir / "report.html").write_text("<html></html>", encoding="utf-8")


def _workflow_job(name: str) -> str:
    workflow = (
        Path(__file__).resolve().parents[2] / ".github" / "workflows" / "benchmark.yml"
    ).read_text(encoding="utf-8")
    match = re.search(
        rf"(?ms)^  {re.escape(name)}:\n(.*?)(?=^  [\w-]+:\n|\Z)", workflow
    )
    assert match is not None, f"missing workflow job: {name}"
    return match.group(1)


def test_catalog_rejects_an_unclassified_suite(tmp_path: Path) -> None:
    suites_dir = tmp_path / "suites"
    suites_dir.mkdir()
    (suites_dir / "known.json").write_text('{"name":"known","tasks":[]}', encoding="utf-8")
    (suites_dir / "new.json").write_text('{"name":"new","tasks":[]}', encoding="utf-8")
    catalog_path = tmp_path / "suites.json"
    catalog_path.write_text(
        '{"version":1,"cases":['
        '{"id":"known","suite":"suites/known.json",'
        '"environment":"isolated"}'
        '] }',
        encoding="utf-8",
    )

    with pytest.raises(CatalogError, match=r"unclassified suites: suites/new\.json"):
        load_catalog(catalog_path=catalog_path, suites_dir=suites_dir)



@pytest.mark.parametrize(
    ("entry", "error"),
    [
        ({"case": "local", "task_ids": ["a"]}, None),
        ({"case": "missing", "task_ids": ["a"]}, r"unknown case"),
        ({"case": [], "task_ids": ["a"]}, r"case must be a non-empty string"),
        ({"case": "manual", "task_ids": ["a"]}, r"opted out of automatic runs"),
        ({"case": "android", "task_ids": ["b"]}, r"does not support android"),
        ({"case": "device", "task_ids": ["a"]}, r"needs external hardware"),
        ({"case": "local", "task_ids": ["a", "z"]}, r"gate tasks not in case local: z"),
        ({"case": "local", "task_ids": []}, r"unique non-empty"),
    ],
)
def test_gate_narrows_catalog_cases_to_known_tasks(tmp_path: Path, entry, error) -> None:
    suites_dir = tmp_path / "suites"
    suites_dir.mkdir()
    (suites_dir / "s.json").write_text(
        '{"name":"s","tasks":[{"id":"a"},{"id":"b","platforms":["ios"]}]}', encoding="utf-8"
    )
    catalog = Catalog(cases=(
        SuiteCase(id="local", suite="suites/s.json", environment="isolated", max_concurrency=2),
        SuiteCase(id="manual", suite="suites/s.json", environment="isolated", runnable=False),
        SuiteCase(id="android", suite="suites/s.json", environment="adb", target_platform="android"),
        SuiteCase(id="device", suite="suites/s.json", environment="external",
                  environment_variable="DEVICE_URL"),
    ))
    gate_path = tmp_path / "gate.json"
    gate_path.write_text(json.dumps({"version": 1, "cases": [entry]}), encoding="utf-8")

    if error:
        with pytest.raises(CatalogError, match=error):
            load_gate(catalog, gate_path=gate_path, suites_dir=suites_dir)
        return
    (case,) = load_gate(catalog, gate_path=gate_path, suites_dir=suites_dir)
    assert (case.id, case.task_ids, case.max_concurrency) == ("local", ["a"], 2)


# Selection rules are tested on a synthetic catalog so adding, retiring, or
# reclassifying a real suite does not require editing these tests.
CATALOG = Catalog(cases=(
    SuiteCase(id="isolated", suite="suites/isolated.json", environment="isolated"),
    SuiteCase(id="manual", suite="suites/manual.json", environment="isolated", runnable=False),
    SuiteCase(id="adb", suite="suites/shared.json", environment="adb", target_platform="android"),
    SuiteCase(id="external", suite="suites/shared.json", environment="external",
              environment_variable="DEVICE_URL", target_platform="ios"),
    SuiteCase(id="device", suite="suites/device.json", environment="external",
              environment_variable="DEVICE_URL"),
))


def _ids(cases) -> list[str]:
    return [case.id for case in cases]


@pytest.mark.parametrize("profile,expected", [
    ("runnable", ["isolated", "adb"]),
    ("hardware", ["adb", "external", "device"]),
    ("adb", ["adb"]),
    ("all", ["isolated", "manual", "adb", "external", "device"]),
])
def test_profile_selects_its_environments_and_skips_manual_cases(profile, expected) -> None:
    assert _ids(select_cases(CATALOG, profile=profile)) == expected


@pytest.mark.parametrize("profile,suite,expected", [
    ("runnable", "suites/manual.json", ["manual"]),
    ("runnable", "suites/shared.json", ["adb"]),
    ("hardware", "suites/shared.json", ["adb", "external"]),
    ("all", "suites/shared.json", ["adb", "external"]),
])
def test_explicit_suite_selects_matching_cases_within_profile(profile, suite, expected) -> None:
    assert _ids(select_cases(CATALOG, profile=profile, suite=suite)) == expected


def test_explicit_suite_outside_profile_or_catalog_is_rejected() -> None:
    with pytest.raises(CatalogError, match="outside the runnable profile"):
        select_cases(CATALOG, profile="runnable", suite="suites/device.json")
    with pytest.raises(CatalogError, match="not in the CI catalog"):
        select_cases(CATALOG, profile="all", suite="suites/missing.json")


def test_comma_separated_suites_select_each_suite_in_request_order() -> None:
    selected = select_cases(
        CATALOG,
        profile="all",
        suite=" suites/shared.json , suites/isolated.json,suites/shared.json,",
    )

    assert _ids(selected) == ["adb", "external", "isolated"]
    with pytest.raises(CatalogError, match="not in the CI catalog"):
        select_cases(CATALOG, profile="all", suite="suites/isolated.json,suites/missing.json")
    for empty_list in (",", " , ,"):
        with pytest.raises(CatalogError, match="no suite paths"):
            select_cases(CATALOG, profile="all", suite=empty_list)
    assert select_cases(CATALOG, profile="runnable", suite="") == select_cases(
        CATALOG, profile="runnable"
    )


@pytest.mark.parametrize("bridge_enabled", [False, True])
@pytest.mark.parametrize("app_installed", [False, True])
def test_adb_baseline_stops_retained_companion_app(monkeypatch, bridge_enabled, app_installed):
    case = next(case for case in load_catalog().cases
                if case.suite == "suites/adb_android_text_editing.json"
                and case.android_phone_bridge == bridge_enabled)
    commands = []
    def run(command, **kwargs):
        commands.append((command, kwargs))
        return run_case_module.subprocess.CompletedProcess(
            command, 0, stdout="package:link.aico.app\n" if app_installed else "",
        )
    monkeypatch.setattr(run_case_module.subprocess, "run", run)
    monkeypatch.setattr(run_case_module, "_run_json", lambda *args, **kwargs: {
        "environment_url": "http://bridge.test",
    })

    url, _ = _environment_url(case, run_id="paired", environment={"ANDROID_SERIAL": "emulator-5554"})

    assert url == "http://bridge.test"
    if bridge_enabled:
        assert commands == []
    elif app_installed:
        assert [command[0][-3:] for command in commands] == [
            ["list", "packages", "link.aico.app"],
            ["am", "force-stop", "link.aico.app"],
        ]
    else:
        assert len(commands) == 1
        assert commands[0][0][-3:] == ["list", "packages", "link.aico.app"]
        assert commands[0][1]["check"] is True


@pytest.mark.parametrize("failing_device", [None, 1])
def test_adb_case_starts_one_bridge_per_leased_device(monkeypatch, tmp_path, failing_device):
    case = SuiteCase(id="wide", suite="suites/wide.json", environment="adb",
                     target_platform="android", max_concurrency=2)
    started, stopped, commands = [], [], []

    def fake_environment_url(case, *, run_id, environment, **kwargs):
        if len(started) == failing_device:
            raise RuntimeError("emulator offline")
        started.append((run_id, environment["ANDROID_SERIAL"]))
        return f"http://bridge-{len(started)}.test", {"pid": len(started)}

    monkeypatch.setattr(run_case_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_case_module, "_environment_url", fake_environment_url)
    monkeypatch.setattr(run_case_module, "_stop_service", stopped.append)
    monkeypatch.setattr(run_case_module, "_stop_daemon_projects_by_run_id", lambda run_id: None)
    monkeypatch.setattr(run_case_module, "_effective_exit_code", lambda code, path: code)
    monkeypatch.setattr(run_case_module.subprocess, "run", lambda command, **kwargs: (
        commands.append(command) or run_case_module.subprocess.CompletedProcess(command, 0)))

    run = lambda: run_case_module.run_case(  # noqa: E731
        case, run_id="ci-wide",
        # A third device is more than the case may use.
        environment={"ANDROID_SERIAL": "emulator-5554, emulator-5556,emulator-5558"},
    )
    if failing_device is not None:
        with pytest.raises(RuntimeError, match="emulator offline"):
            run()
        assert stopped == [{"pid": 1}]  # The device that did start is released.
        return
    assert run() == 0
    assert started == [("ci-wide", "emulator-5554"), ("ci-wide-d1", "emulator-5556")]
    command, = commands
    assert command[command.index("--environment-url") + 1] == "http://bridge-1.test"
    assert command[command.index("--additional-environment-url") + 1] == "http://bridge-2.test"
    assert stopped == [{"pid": 1}, {"pid": 2}]


def test_external_case_reads_its_named_environment_variable() -> None:
    case = next(
        item
        for item in load_catalog().cases
        if item.id == "aico-app-ios"
    )

    url, service = _environment_url(
        case,
        run_id="test-run",
        environment={case.environment_variable: "http://bridge.test:9000"},
    )

    assert url == "http://bridge.test:9000"
    assert service is None


def test_ci_maps_unprefixed_action_variables_to_benchmark_runtime() -> None:
    runtime = _runtime_environment(
        {
            "BENCHMARK_AGENT_MODEL": "agent-model",
            "BENCHMARK_JUDGE_API_KEY": "judge-key",
            "DAEMON_IMAGE": "agent-daemon:test",
            "LANGFUSE_PUBLIC_KEY": "langfuse-key",
            "BENCHMARK_TELEMETRY": "1",
            "LANGFUSE_HTTPS_PROXY": "http://proxy.test:8080",
        }
    )

    assert runtime["AICO_BENCHMARK_AGENT_MODEL"] == "agent-model"
    assert runtime["AICO_BENCHMARK_JUDGE_API_KEY"] == "judge-key"
    assert runtime["AICO_DAEMON_IMAGE"] == "agent-daemon:test"
    assert runtime["LANGFUSE_PUBLIC_KEY"] == "langfuse-key"
    assert runtime["AICO_BENCHMARK_TELEMETRY"] == "1"
    assert runtime["AICO_LANGFUSE_HTTPS_PROXY"] == "http://proxy.test:8080"
    assert "AICO_BENCHMARK_TELEMETRY" not in _runtime_environment({})
    assert "AICO_LANGFUSE_HTTPS_PROXY" not in _runtime_environment({})


def test_ci_uses_prepared_images_only_when_explicitly_enabled() -> None:
    assert _images_prepared({"BENCHMARK_CI_IMAGES_PREPARED": "1"}) is True
    assert _images_prepared({}) is False


def test_realtime_case_is_explicitly_selectable_but_not_automatic() -> None:
    case = SuiteCase(id="realtime", suite="suites/realtime.json", environment="isolated",
                     execution_mode="realtime-text", runnable=False)
    catalog = Catalog(cases=(case,))
    assert select_cases(catalog, profile="runnable", suite=case.suite) == (case,)
    assert select_cases(catalog, profile="runnable") == ()


def test_benchmark_case_reuses_prepared_daemon_image(monkeypatch, tmp_path: Path) -> None:
    case = next(item for item in load_catalog().cases if item.environment == "isolated")
    captured = {}

    def fake_run(command, **kwargs):
        captured["command"] = command
        return run_case_module.subprocess.CompletedProcess(command, 0)

    monkeypatch.setattr(run_case_module.subprocess, "run", fake_run)
    monkeypatch.setattr(run_case_module, "BENCHMARK_ROOT", tmp_path)

    run_case_module.run_case(
        case,
        run_id="ci-test",
        environment={"BENCHMARK_CI_IMAGES_PREPARED": "1"},
    )

    assert "--no-build-daemon-image" in captured["command"]


@pytest.mark.parametrize("statuses", [
    ["skipped", "skipped"],
    ["passed", "skipped"],
    ["passed", "failed"],
])
def test_ci_accepts_a_complete_run_regardless_of_task_outcomes(
    tmp_path: Path, statuses: list[str],
) -> None:
    totals = {"tasks": len(statuses), "judge_error": 0, "timeout": 0}
    for status in ("passed", "failed", "skipped"):
        totals[status] = statuses.count(status)
    manifest = tmp_path / "manifest.json"
    manifest.write_text(json.dumps({"totals": totals}), encoding="utf-8")
    (tmp_path / "results.jsonl").write_text(
        "".join(
            json.dumps({"task_id": f"task-{i}", "attempt": 1, "status": status, "metrics": {}}) + "\n"
            for i, status in enumerate(statuses)
        ),
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert _effective_exit_code(0, manifest) == 0


@pytest.mark.parametrize("case_id", ["adb_android_basic", "adb_android_text_editing-aidenbridge", "aidenbridge-capabilities-android"])
@pytest.mark.parametrize("complete", [True, False])
def test_android_cases_use_run_completeness_not_task_pass_rate(
    monkeypatch, tmp_path: Path, case_id: str, complete: bool,
) -> None:
    case = next(item for item in load_catalog().cases if item.id == case_id)
    run_dir = tmp_path / "runs" / "ci-test"
    run_dir.mkdir(parents=True)
    (run_dir / "manifest.json").write_text(
        '{"totals":{"tasks":2,"passed":1,"failed":1,"skipped":0}}',
        encoding="utf-8",
    )
    (run_dir / "results.jsonl").write_text(
        '{"task_id":"passed","attempt":1,"status":"passed"}\n'
        + ('{"task_id":"failed","attempt":1,"status":"failed"}\n' if complete else ''),
        encoding="utf-8",
    )
    _write_generated_reports(run_dir)
    monkeypatch.setattr(run_case_module, "BENCHMARK_ROOT", tmp_path)
    monkeypatch.setattr(run_case_module, "_environment_url", lambda *args, **kwargs: ("http://bridge.test", None))
    monkeypatch.setattr(run_case_module, "_stop_daemon_projects_by_run_id", lambda run_id: None)
    monkeypatch.setattr(run_case_module, "_stop_service", lambda service: None)
    network_cleanup = []
    monkeypatch.setattr(run_case_module, "remove_board_network", network_cleanup.append)
    commands = []
    def run(command, **kwargs):
        commands.append(command)
        return run_case_module.subprocess.CompletedProcess(command, 0)
    monkeypatch.setattr(run_case_module.subprocess, "run", run)

    assert run_case_module.run_case(
        case, run_id="ci-test", environment={"ANDROID_SERIAL": "emulator-5554"},
    ) == (0 if complete else 1)
    assert ("--android-phone-bridge-serial" in commands[0]) == case.android_phone_bridge
    assert network_cleanup == (["emulator-5554"] if case.android_phone_bridge else [])


@pytest.mark.parametrize("case_id", ["adb_android_text_editing", "adb_android_text_editing-aidenbridge"])
def test_only_bridge_cases_start_adb_without_native_text_insertion(monkeypatch, case_id: str) -> None:
    case = next(item for item in load_catalog().cases if item.id == case_id)
    commands = []
    monkeypatch.setattr(run_case_module, "_run_json", lambda command, **kwargs: (
        commands.append(command) or {"environment_url": "http://bridge.test"}))
    monkeypatch.setattr(run_case_module.subprocess, "run", lambda command, **kwargs: (
        run_case_module.subprocess.CompletedProcess(command, 0, stdout="")))

    run_case_module._environment_url(case, run_id="ci-test", environment={"ANDROID_SERIAL": "emulator-5554"})

    disabled = commands[0][-2:] == ["--unicode-input-method", "none"]
    assert disabled == case.android_phone_bridge


@pytest.mark.parametrize(
    "metrics",
    [
        {"agent_error": "agent request failed", "failure_class": "unknown"},
        {"error": "setup failed", "failure_class": "environment"},
    ],
)
def test_ci_allows_complete_run_with_task_execution_error(
    tmp_path: Path,
    metrics: dict[str, str],
) -> None:
    manifest = tmp_path / "manifest.json"
    manifest.write_text(
        '{"totals":{"tasks":1,"passed":0,"failed":1,"skipped":0,'
        '"judge_error":0,"timeout":0}}',
        encoding="utf-8",
    )
    (tmp_path / "results.jsonl").write_text(
        json.dumps(
            {
                "task_id": "task-1",
                "attempt": 1,
                "status": "failed",
                "metrics": metrics,
            }
        )
        + "\n",
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert _effective_exit_code(0, manifest) == 0
    assert _incomplete_run_reasons(0, manifest) == []


@pytest.mark.parametrize("versions,mixed", [
    (["abc", "abc", None], False),
    (["abc", "def", "abc"], True),
    (["abc", None, "def"], True),
])
def test_ci_checks_mobilegym_versions_across_task_attempts(tmp_path, versions, mixed):
    manifest = tmp_path / "manifest.json"
    # Startup metadata cannot override the versions of the phones actually used.
    manifest.write_text(json.dumps({"mobilegym_commit": "abc", "totals": {
        "tasks": 3, "passed": 3, "failed": 0, "skipped": 0,
    }}))
    rows = [
        {"task_id": "clock", "attempt": attempt, "status": "passed",
         "metrics": {"mobilegym_commit": version} if version else {}}
        for attempt, version in enumerate(versions, 1)
    ]
    (tmp_path / "results.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows))
    _write_generated_reports(tmp_path)
    assert _incomplete_run_reasons(0, manifest) == (["mobilegym_version_mixed"] if mixed else [])
    assert _effective_exit_code(0, manifest) == int(mixed)


def test_ci_rejects_results_that_do_not_match_manifest_totals(tmp_path: Path) -> None:
    manifest = tmp_path / "manifest.json"
    manifest.write_text(
        '{"totals":{"tasks":2,"passed":1,"failed":1,"skipped":0,'
        '"judge_error":0,"timeout":0}}',
        encoding="utf-8",
    )
    (tmp_path / "results.jsonl").write_text(
        '{"task_id":"task-1","attempt":1,"status":"passed","metrics":{}}\n',
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert _effective_exit_code(0, manifest) == 1
    assert _incomplete_run_reasons(0, manifest) == [
        "results=1/2",
        "results_totals_mismatch",
    ]


def test_ci_rejects_a_run_without_generated_reports(tmp_path: Path) -> None:
    manifest = tmp_path / "manifest.json"
    manifest.write_text(
        '{"totals":{"tasks":1,"passed":1,"failed":0,"skipped":0,'
        '"judge_error":0,"timeout":0}}',
        encoding="utf-8",
    )
    (tmp_path / "results.jsonl").write_text(
        '{"task_id":"task-1","attempt":1,"status":"passed","metrics":{}}\n',
        encoding="utf-8",
    )

    assert _effective_exit_code(0, manifest) == 1
    assert _incomplete_run_reasons(0, manifest) == [
        "metrics_missing",
        "summary_missing",
        "report_missing",
    ]


@pytest.mark.parametrize("error_status", ["judge_error", "timeout"])
def test_ci_allows_complete_run_with_judge_error_or_timeout(
    tmp_path: Path,
    error_status: str,
) -> None:
    manifest = tmp_path / "manifest.json"
    totals = {
        "tasks": 2,
        "passed": 1,
        "failed": 0,
        "skipped": 0,
        "judge_error": int(error_status == "judge_error"),
        "timeout": int(error_status == "timeout"),
    }
    manifest.write_text(json.dumps({"totals": totals}), encoding="utf-8")
    (tmp_path / "results.jsonl").write_text(
        '{"task_id":"passed","attempt":1,"status":"passed","metrics":{}}\n'
        + json.dumps(
            {
                "task_id": "error",
                "attempt": 1,
                "status": error_status,
                "metrics": {"error": "boom"},
            }
        )
        + "\n",
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert _effective_exit_code(1, manifest) == 0
    assert _incomplete_run_reasons(1, manifest) == []

    (tmp_path / "report.html").unlink()
    assert _effective_exit_code(1, manifest) == 1
    assert _incomplete_run_reasons(1, manifest) == ["report_missing"]


@pytest.mark.parametrize("metrics, reason", [
    ({"preconditions_passed": False}, "invalid_preconditions=1"),
    ({"adb_pool_error": "interrupted"}, "adb_pool_errors=1"),
])
def test_ci_flags_invalid_start_state_without_conflating_agent_failures(tmp_path, metrics, reason):
    manifest = tmp_path / "manifest.json"
    manifest.write_text(json.dumps({"totals": {"tasks": 2, "passed": 0, "failed": 1,
                                               "skipped": 1, "judge_error": 0, "timeout": 0}}))
    (tmp_path / "results.jsonl").write_text(
        json.dumps({"task_id": "agent-failure", "attempt": 1, "status": "failed",
                    "metrics": {"agent_eligible": True}}) + "\n"
        + json.dumps({"task_id": "bad-setup", "attempt": 1, "status": "skipped",
                      "metrics": {"agent_eligible": False, **metrics}}) + "\n"
    )
    _write_generated_reports(tmp_path)
    assert reason in _incomplete_run_reasons(0, manifest)
    assert _effective_exit_code(0, manifest) == 1


def test_ci_rejects_anomalous_exit_after_complete_artifacts(tmp_path: Path) -> None:
    manifest = tmp_path / "manifest.json"
    manifest.write_text(
        '{"totals":{"tasks":1,"passed":1,"failed":0,"skipped":0,'
        '"judge_error":0,"timeout":0}}',
        encoding="utf-8",
    )
    (tmp_path / "results.jsonl").write_text(
        '{"task_id":"task-1","attempt":1,"status":"passed","metrics":{}}\n',
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert _effective_exit_code(1, manifest) == 1
    assert "runner_exit=1,expected=0" in _incomplete_run_reasons(1, manifest)


def test_ci_rejects_duplicate_result_identities(tmp_path: Path) -> None:
    manifest = tmp_path / "manifest.json"
    manifest.write_text(
        '{"totals":{"tasks":2,"passed":1,"failed":1,"skipped":0,'
        '"judge_error":0,"timeout":0}}',
        encoding="utf-8",
    )
    (tmp_path / "results.jsonl").write_text(
        '{"task_id":"task-1","attempt":1,"status":"passed","metrics":{}}\n'
        '{"task_id":"task-1","attempt":1,"status":"failed","metrics":{}}\n',
        encoding="utf-8",
    )
    _write_generated_reports(tmp_path)

    assert "duplicate_result_identity" in _incomplete_run_reasons(0, manifest)


def _benchmark_run_upload_paths() -> list[tuple[str, str]]:
    """Every upload-artifact path that reaches into benchmark/runs, in any workflow."""
    workflows = Path(__file__).resolve().parents[2] / ".github" / "workflows"
    paths = []
    for workflow in sorted(workflows.glob("*.yml")):
        text = workflow.read_text(encoding="utf-8")
        for step in re.split(r"(?m)^\s+- ", text):
            if "actions/upload-artifact" not in step:
                continue
            block = re.search(r"(?ms)^(\s+)path: \|\n(.*?)(?=^\1\S|\Z)", step)
            lines = block.group(2).splitlines() if block else [
                re.search(r"(?m)^\s+path: (.+)$", step).group(1)
            ]
            paths += [
                (workflow.name, _expand_workflow_env(text, line.strip())) for line in lines
                if line.strip() and not line.strip().startswith("#")
            ]
    return [(workflow, path) for workflow, path in paths if "benchmark/runs" in path]


def _expand_workflow_env(workflow_text: str, path: str) -> str:
    """Substitute ${{ env.NAME }} with its value from the workflow's env blocks."""
    def value(match: re.Match[str]) -> str:
        definition = re.search(rf"(?m)^\s+{match.group(1)}: (.+)$", workflow_text)
        assert definition, f"undefined workflow env {match.group(1)} in {path}"
        return definition.group(1).strip()
    return re.sub(r"\$\{\{ env\.(\w+) \}\}", value, path)


def test_workflow_artifacts_upload_only_named_files_from_benchmark_runs() -> None:
    # Run directories hold materialized agent.toml, experiment-agent.toml, and
    # control tokens. upload-artifact expands directories and broad globs
    # recursively, so every path must end in a concrete file name: this rejects
    # benchmark/runs, runs/, runs/**, and .../* in every workflow and step.
    # ${{ env.NAME }} paths are checked after substituting their values.
    paths = _benchmark_run_upload_paths()
    assert {workflow for workflow, _ in paths} >= {"benchmark.yml", "agent-experiment.yml"}
    for workflow, path in paths:
        name = path.rsplit("/", 1)[-1]
        # Only the two named evaluation screenshots are permitted, not arbitrary
        # image globs or directories that might sweep in credentials.
        assert (re.fullmatch(r"[\w.-]+\.(json|jsonl|md|html|log)", name)
                or name in {"pre.jpg", "post.jpg"}), f"{workflow}: {path}"


def test_phone_service_key_only_reaches_mobilegym_bridge(monkeypatch):
    case = SuiteCase(id="phone", suite="suites/example.json", environment="mobilegym")
    service = {"environment_url": "http://bridge", "pid": 42}
    stopped = []

    def startup(command, *, environment, **kwargs):
        assert command[command.index("--phone-api-url") + 1] == "http://phone"
        assert environment["MOBILEGYM_API_KEY"] == "service-key"
        assert "service-key" not in command
        return service

    def runner(command, *, env, **kwargs):
        assert command[command.index("--environment-url") + 1] == "http://bridge"
        assert "MOBILEGYM_API_KEY" not in env
        return run_case_module.subprocess.CompletedProcess(command, 0)

    monkeypatch.setattr(run_case_module, "_run_json", startup)
    monkeypatch.setattr(run_case_module.subprocess, "run", runner)
    monkeypatch.setattr(run_case_module, "_stop_daemon_projects_by_run_id", lambda _: None)
    monkeypatch.setattr(run_case_module, "_stop_service", stopped.append)
    monkeypatch.setattr(run_case_module, "_effective_exit_code", lambda code, _: code)
    env = {"MOBILEGYM_PHONE_API_URL": "http://phone", "MOBILEGYM_API_KEY": "service-key"}
    assert run_case_module.run_case(case, run_id="remote", environment=env) == 0
    assert stopped == [service]


@pytest.mark.skipif(run_case_module.sys.platform != "linux", reason="Linux CI process lifecycle")
@pytest.mark.parametrize("fallback", [False, True])
@pytest.mark.parametrize("already_stopping", [False, True])
def test_ci_waits_for_detached_bridge_to_release_phones(tmp_path, monkeypatch, fallback, already_stopping):
    import subprocess
    import sys

    if fallback:
        monkeypatch.delattr(run_case_module.os, "pidfd_open", raising=False)
    released = tmp_path / "released"
    program = """
import signal, sys, time
from pathlib import Path

def stop(*_):
    time.sleep(0.15)
    Path(sys.argv[1]).touch()
    sys.exit(0)

signal.signal(signal.SIGTERM, stop)
print("ready", flush=True)
if sys.argv[2] == "True":
    stop()
signal.pause()
"""
    with subprocess.Popen([sys.executable, "-c", program, str(released), str(already_stopping)],
                          stdout=subprocess.PIPE) as bridge:
        try:
            assert bridge.stdout.readline() == b"ready\n"
            service = {"type": "mobilegym-env", "pid": bridge.pid}
            if already_stopping:
                service["lifetime_file"] = str(tmp_path / "already-removed")
            run_case_module._stop_service(service)
            assert released.exists()
        finally:
            if bridge.poll() is None:
                bridge.kill()
