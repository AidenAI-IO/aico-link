"""Stop each Benchmark attempt's workers before removing its Compose resources."""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import time
import urllib.request
from collections import defaultdict


PROJECT = re.compile(r"aico-benchmark-agent-ci-([0-9]+)-([0-9]+)-[a-z0-9_-]+")
SCOPE = re.compile(r"aico-benchmark-ci-([0-9]+)-([0-9]+)(?:-retry)?\.scope")
Attempt = tuple[str, str]


def resources() -> dict[Attempt, dict[str, list[str]]]:
    # Inspect networks independently. A cancellation during Compose create or
    # down can leave a network without a container to identify its owner.
    found = defaultdict(lambda: {"container": [], "network": []})
    for kind, label, field in (
        ("container", "com.docker.compose.service=daemon", ".Config.Labels"),
        ("network", "com.docker.compose.network=default", ".Labels"),
    ):
        args = ["docker", kind, "ls", "-q", "--filter", f"label={label}"]
        if kind == "container":
            args.append("--all")
        ids = subprocess.check_output(args, text=True, timeout=30).split()
        if not ids:
            continue
        fmt = '{{.Id}} {{.Name}} {{index ' + field + ' "com.docker.compose.project"}}'
        lines = subprocess.check_output(
            ["docker", kind, "inspect", "--format", fmt, *ids], text=True, timeout=30,
        )
        for line in lines.splitlines():
            fields = line.split(maxsplit=2)
            if len(fields) != 3:
                continue
            ident, name, project = fields
            match = PROJECT.fullmatch(project)
            suffix = "-daemon-1" if kind == "container" else "_default"
            if match and name.lstrip("/") == project + suffix:
                found[match.groups()][kind].append(ident)
    return dict(found)


def completed(attempt: Attempt) -> bool:
    run, number = attempt
    url = (f"{os.environ['GITHUB_API_URL']}/repos/{os.environ['GITHUB_REPOSITORY']}"
           f"/actions/runs/{run}/attempts/{number}")
    request = urllib.request.Request(url, headers={"Authorization": f"Bearer {os.environ['GH_TOKEN']}"})
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = json.load(response)
    except (OSError, ValueError) as exc:
        print(f"::warning::Keeping resources for {run}/{number}, status unavailable ({exc})")
        return False
    return (str(data.get("id")) == run and str(data.get("run_attempt")) == number
            and data.get("status") == "completed")


def worker_scopes() -> dict[Attempt, list[str]]:
    # A job can be killed before its first container appears. Include
    # workers that have not yet created any Docker resources.
    units = subprocess.check_output([
        "systemctl", "--user", "list-units", "--no-legend", "--plain", "--no-pager", "--full",
        "aico-benchmark-ci-*.scope",
    ], text=True, timeout=15)
    found = defaultdict(list)
    for line in units.splitlines():
        name = line.split(maxsplit=1)[0]
        if match := SCOPE.fullmatch(name):
            found[match.groups()].append(name)
    return dict(found)


def cleanup(current: Attempt, *, previous: bool) -> None:
    scopes = worker_scopes()
    targets = {current}
    if previous:
        targets = {key for key in resources().keys() | scopes.keys() if key != current and completed(key)}
    if not targets:
        return
    for attempt in sorted(targets):
        for unit in scopes.get(attempt, []):
            # A scope may exit on its own between list-units and stop.
            result = subprocess.run(["systemctl", "--user", "stop", unit], timeout=100)
            if result.returncode and unit in worker_scopes().get(attempt, []):
                result.check_returncode()
    # Docker can still be finishing an in-flight start or detaching endpoints.
    # Re-read IDs after every pass. Never remove by a reusable name.
    for retry in range(4):
        inventory = resources()
        remaining = targets.intersection(inventory)
        if not remaining:
            return
        if retry == 3:
            raise RuntimeError(f"Benchmark resources still present for {sorted(remaining)}")
        for key in sorted(remaining):
            for kind, ids in inventory[key].items():
                if ids:
                    print(f"Removing {len(ids)} {kind}(s) for Benchmark {key[0]}/{key[1]}", flush=True)
                    flags = ["--force"] if kind == "container" else []
                    subprocess.run(["docker", kind, "rm", *flags, *ids],
                                   stdout=subprocess.DEVNULL, timeout=90)
        time.sleep(1)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--previous", action="store_true")
    arguments = parser.parse_args()
    cleanup((os.environ["GITHUB_RUN_ID"], os.environ["GITHUB_RUN_ATTEMPT"]), previous=arguments.previous)
