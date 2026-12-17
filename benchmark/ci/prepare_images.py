from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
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


def prepare_images(
    *,
    matrix_json: str,
    daemon_image: str,
    daemon_dockerfile: str,
) -> None:
    daemon_environment = dict(os.environ)
    key = daemon_environment.pop("MOBILEGYM_API_KEY", "")
    url = daemon_environment.get("MOBILEGYM_PHONE_API_URL")
    if "mobilegym" in _matrix_environments(matrix_json) and url:
        validate_service(url, key)
        response = httpx.get(url.rstrip("/") + "/v1/capacity", trust_env=False,
                             headers={"Authorization": f"Bearer {key}"}, timeout=10)
        response.raise_for_status()
        print("MobileGym available phones:", response.json()["available"])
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
    except (httpx.HTTPError, OSError, ValueError, subprocess.CalledProcessError, RuntimeError) as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(cli())
