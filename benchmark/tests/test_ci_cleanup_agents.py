import io
import json
import subprocess

import pytest

from ci import cleanup_agents as cleanup


@pytest.mark.parametrize("previous", [True, False])
def test_cleanup_stops_only_owned_workers_and_rechecks_docker(monkeypatch, previous):
    current = ("123", "2")
    cancelled = ("123", "1")
    target = cancelled if previous else current
    active = ("124", "1")
    unknown = ("125", "1")
    inventory = {key: {"container": [f"c{key}"], "network": [f"n{key}"]}
                 for key in (current, cancelled, active, unknown)}
    stopped = []
    lookups = []

    def status(request, **kwargs):
        _, run, _, number = request.full_url.rsplit("/", 3)
        lookups.append((run, number))
        if (run, number) == unknown:
            raise OSError("status unavailable")
        result = {"id": int(run), "run_attempt": int(number),
                  "status": "in_progress" if (run, number) == active else "completed"}
        return io.BytesIO(json.dumps(result).encode())

    def remove(command, **kwargs):
        if command[0] == "systemctl":
            assert command[-1] == f"aico-benchmark-ci-{target[0]}-{target[1]}.scope"
            stopped.append(target)
            # A worker finished creating this container during cancellation.
            inventory[target]["container"].append("late")
            return subprocess.CompletedProcess(command, 0)
        assert stopped == [target]
        if command[1] == "container":
            assert command[-2:] == [f"c{target}", "late"]
            inventory[target]["container"] = []
        else:
            assert not inventory[target]["container"]
            assert command[-1] == f"n{target}"
            inventory.pop(target)

    monkeypatch.setenv("GITHUB_API_URL", "https://example.invalid")
    monkeypatch.setenv("GITHUB_REPOSITORY", "org/repo")
    monkeypatch.setenv("GH_TOKEN", "fixture")
    monkeypatch.setattr(cleanup.urllib.request, "urlopen", status)
    monkeypatch.setattr(cleanup, "resources", lambda: inventory)
    monkeypatch.setattr(subprocess, "check_output", lambda *args, **kwargs: "\n".join(
        f"aico-benchmark-ci-{run}-{number}.scope loaded active running" for run, number in inventory
    ))
    monkeypatch.setattr(cleanup.time, "sleep", lambda _: None)
    monkeypatch.setattr(subprocess, "run", remove)
    cleanup.cleanup(current, previous=previous)
    assert set(inventory) == {current, cancelled, active, unknown} - {target}
    assert current not in lookups and (previous or not lookups)


def test_inventory_recognizes_network_without_container_and_ignores_unrelated_projects(monkeypatch):
    project = "aico-benchmark-agent-ci-123-2-retry-pool-1"

    def output(command, **kwargs):
        if "ls" in command:
            return "one two" if command[1] == "network" else "three"
        if command[1] == "container":
            return f"three /foreign-daemon-1 {project}\n"
        return f"one {project}_default {project}\ntwo developer_default developer\n"

    monkeypatch.setattr(subprocess, "check_output", output)
    assert cleanup.resources() == {("123", "2"): {"container": [], "network": ["one"]}}
