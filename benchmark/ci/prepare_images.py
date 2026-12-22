from __future__ import annotations

import argparse
import hashlib
import json
import os
import subprocess
import sys
import time
from typing import Any

import httpx

from ci.plan import BENCHMARK_ROOT
from mobilegym.bridge.remote import validate_service


DOCKER_DIR = BENCHMARK_ROOT / "docker"
DAEMON_COMPOSE_FILE = DOCKER_DIR / "docker-compose.agent-daemon.yml"


def _matrix_environments(matrix_json: str) -> set[str]:
    try:
        matrix: Any = json.loads(matrix_json)
        cases = matrix["include"]
    except (json.JSONDecodeError, KeyError, TypeError) as exc:
        raise ValueError("invalid benchmark matrix JSON") from exc
    if not isinstance(cases, list):
        raise ValueError("benchmark matrix include must be a list")
    return {
        str(case.get("environment") or "")
        for case in cases
        if isinstance(case, dict)
    }


def mobilegym_capacity(url: str, key: str) -> int:
    """Return total phone slots. A busy service can have zero free slots."""
    validate_service(url, key)
    try:
        # A restarting phone service may take a few seconds to accept traffic.
        # Only repeat the read on transport errors, never on bad credentials.
        for attempt in range(6):
            try:
                response = httpx.get(
                    url.rstrip("/") + "/v1/capacity", trust_env=False,
                    headers={"Authorization": f"Bearer {key}"}, timeout=10,
                )
                break
            except httpx.TransportError:
                if attempt == 5:
                    raise
                time.sleep(3)
        response.raise_for_status()
        usage = response.json()
    except httpx.HTTPStatusError as exc:
        raise ValueError(f"MobileGym capacity check returned HTTP {exc.response.status_code}") from exc
    except (httpx.HTTPError, httpx.InvalidURL, OSError, ValueError) as exc:
        raise ValueError(f"MobileGym capacity check failed ({type(exc).__name__})") from exc
    if not isinstance(usage, dict):
        raise ValueError("MobileGym returned an invalid capacity response")
    capacity = usage.get("capacity")
    available = usage.get("available")
    if type(capacity) is not int or capacity < 1:
        raise ValueError("MobileGym returned an invalid capacity")
    if type(available) is not int or not 0 <= available <= capacity:
        raise ValueError("MobileGym returned an invalid available phone count")
    if source_digest := usage.get("scroll_lab_sha256"):
        fixture = json.loads((BENCHMARK_ROOT / "mobilegym/scroll_lab.json").read_text(encoding="utf-8"))
        if source_digest != hashlib.sha256(json.dumps(fixture, sort_keys=True).encode()).hexdigest():
            print("::warning::Scroll Lab data changed. Refresh the fixture and suites per benchmark/mobilegym/README.md")
    print(f"MobileGym available phones: {available}/{capacity}")
    return capacity


def prepare_images(
    *,
    matrix_json: str,
    daemon_image: str,
    daemon_dockerfile: str,
) -> None:
    daemon_environment = dict(os.environ)
    key = daemon_environment.pop("MOBILEGYM_API_KEY", "")
    url = daemon_environment.pop("MOBILEGYM_PHONE_API_URL", "")
    # Fail before building only when every case needs the phone service.
    # Mixed jobs check capacity in run_cases on each pass, including gate retries.
    if _matrix_environments(matrix_json) == {"mobilegym"}:
        capacity = mobilegym_capacity(url, key)
        if github_env := os.getenv("GITHUB_ENV"):
            with open(github_env, "a") as stream:
                print(f"BENCHMARK_MOBILEGYM_CAPACITY={capacity}", file=stream)
    daemon_environment["AICO_DAEMON_IMAGE"] = daemon_image
    daemon_environment["DAEMON_DOCKERFILE"] = daemon_dockerfile
    subprocess.run(
        ["docker", "compose", "-f", str(DAEMON_COMPOSE_FILE), "build", "daemon"],
        cwd=DOCKER_DIR,
        env=daemon_environment,
        check=True,
    )


def cli(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Prepare benchmark CI Docker images")
    parser.add_argument("--matrix-json", required=True)
    parser.add_argument("--daemon-image", required=True)
    parser.add_argument("--daemon-dockerfile", required=True)
    args = parser.parse_args(argv)
    try:
        prepare_images(
            matrix_json=args.matrix_json,
            daemon_image=args.daemon_image,
            daemon_dockerfile=args.daemon_dockerfile,
        )
    except (OSError, ValueError, subprocess.CalledProcessError, RuntimeError) as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(cli())
