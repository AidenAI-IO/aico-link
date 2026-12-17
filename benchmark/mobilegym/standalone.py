"""Connect to the phone API or own a private instance for this bridge."""

from __future__ import annotations

import os
import secrets
import subprocess
import tempfile
from contextlib import contextmanager
from pathlib import Path

from .bridge.remote import validate_service


REPOSITORY = "https://github.com/AidenAI-IO/mobilegym.git"
REVISION = (Path(__file__).with_name("service-revision")).read_text().strip()
COLD_START_SEC = 1800


def service_directory() -> Path:
    """Cache the pinned service checkout outside the benchmark tree."""
    if root := os.getenv("MOBILEGYM_SERVICE_DIR"):
        path = Path(root).expanduser().resolve()
        if not (path / "service/compose.yaml").is_file():
            raise ValueError("MOBILEGYM_SERVICE_DIR must contain service/compose.yaml")
        return path

    cache = Path.home() / ".cache" / "aico" / "mobilegym"
    checkout = cache / REVISION
    if not (checkout / "service/compose.yaml").is_file():
        cache.mkdir(parents=True, exist_ok=True)
        # Publish only a complete checkout. Concurrent first launches can race.
        with tempfile.TemporaryDirectory(dir=cache) as temp:
            staging = Path(temp) / "checkout"
            subprocess.run(["git", "init", "-q", str(staging)], check=True)
            subprocess.run(["git", "fetch", "--depth=1", REPOSITORY, REVISION],
                           cwd=staging, check=True, timeout=900)
            subprocess.run(["git", "checkout", "--detach", REVISION], cwd=staging, check=True)
            try:
                staging.rename(checkout)
            except OSError:
                if not (checkout / "service/compose.yaml").is_file():
                    raise
    return checkout


@contextmanager
def phone_service(url: str, count: int):
    """Never build, replace or tear down an explicitly configured service."""
    url = url or os.environ.get("MOBILEGYM_PHONE_API_URL", "")
    if url:
        key = os.environ.get("MOBILEGYM_API_KEY", "")
        validate_service(url, key)
        yield url, key
        return

    root = service_directory()
    project = "aico-phone-" + secrets.token_hex(8)
    key = secrets.token_hex(32)
    env = dict(os.environ, MOBILEGYM_API_KEY=key, MOBILEGYM_PORT="0", MOBILEGYM_CAPACITY=str(count),
               MOBILEGYM_ACTION_DELAY_SEC="1.0")
    compose = ["docker", "compose", "-p", project, "-f", "service/compose.yaml"]
    try:
        subprocess.run([*compose, "up", "-d", "--build", "--wait", "--wait-timeout", "120"],
                       cwd=root, env=env, check=True, timeout=COLD_START_SEC)
        address = subprocess.check_output([*compose, "port", "web", "9090"], cwd=root, env=env,
                                          text=True, timeout=15).strip()
        host, _, port = address.rpartition(":")
        if host != "127.0.0.1" or not port.isdigit():
            raise RuntimeError("MobileGym did not publish an API port on loopback")
        yield "http://" + address, key
    finally:
        subprocess.run([*compose, "down", "--remove-orphans", "--rmi", "local"],
                       cwd=root, env=env, check=True, timeout=90)
