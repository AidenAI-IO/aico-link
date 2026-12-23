"""Shared environment management for Benchmark and SkillOpt WebUIs.

This module provides MobileGym environment management functionality that can be
used by both benchmark/runner/webui.py and skillopt/webui.py.
"""

from __future__ import annotations

import dataclasses as dc
import ipaddress
import os
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Mapping


DEFAULT_MOBILEGYM_READY_TIMEOUT_SEC = 200
DEFAULT_MOBILEGYM_PARALLEL_ENVS = 1
LOG_TAIL_BYTES = 96 * 1024


@dc.dataclass
class MobileGymEnvironment:
    id: str
    name: str
    endpoint: str
    public_endpoint: str
    status: str = "starting"
    message: str = ""
    created_at: str = ""
    started_at: str = ""
    stopped_at: str = ""
    bridge_port: int = 0
    log_path: str = ""
    type: str = "mobilegym"
    parallel_envs: int = DEFAULT_MOBILEGYM_PARALLEL_ENVS


def bridge_environment(source: Mapping[str, str]) -> dict[str, str]:
    """Keep model and publication credentials out of the Bridge process."""
    return {k: v for k, v in source.items() if k in {
        "PATH", "HOME", "LANG", "LC_ALL", "SYSTEMROOT", "TMPDIR", "MOBILEGYM_API_KEY",
        "MOBILEGYM_PHONE_API_URL", "SSL_CERT_FILE", "USERPROFILE", "APPDATA", "LOCALAPPDATA",
        "RUNNER_TRACKING_ID",
    }}


def start_local_bridge_process(
    command: list[str], log_path: Path, *, cwd: Path | None = None
) -> subprocess.Popen:
    """Launch an ADB or desktop bridge with both output streams in its log."""
    append_log(log_path, "$ " + " ".join(command))
    with log_path.open("ab") as log:
        return subprocess.Popen(
            command,
            cwd=str(cwd or Path(__file__).resolve().parents[1]),
            stdout=log,
            stderr=subprocess.STDOUT,
            start_new_session=os.name == "posix",
        )


def stop_remote_bridge(proc: subprocess.Popen) -> None:
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=100)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


def start_remote_bridge(
    *, phone_api_url: str, parallel_envs: int, log_path: Path, ready_timeout_sec: int,
    bridge_port: int = 0, timing: bool = False, managed: bool = False,
    inherit_process_group: bool = False, lifetime_file: Path | None = None,
    allow_partial: bool = False, environment: Mapping[str, str] | None = None,
    cancelled: threading.Event | None = None,
) -> tuple[subprocess.Popen, str]:
    """Start the local Bridge only. The phone service owns all browsers."""
    from mobilegym.bridge.remote import validate_service

    source = os.environ if environment is None else environment
    phone_api_url = phone_api_url or source.get("MOBILEGYM_PHONE_API_URL", "")
    validate_service(phone_api_url, source.get("MOBILEGYM_API_KEY", ""))
    host = mobilegym_bridge_bind_host()
    log_path.parent.mkdir(parents=True, exist_ok=True)
    # Use a fresh readiness file per launch. Probing a fixed port alone could
    # attach this run to another user's already running bridge.
    with tempfile.TemporaryDirectory() as temp:
        ready = Path(temp) / "url"
        # Leave time for allocation, lease cleanup and Bridge startup.
        pool_retry_sec = ready_timeout_sec - min(60, ready_timeout_sec // 2)
        command = [
            sys.executable, "-B", "-m", "mobilegym.scripts.start_simulator",
            "--phone-api-url", phone_api_url, "--parallel-envs", str(parallel_envs),
            "--pool-retry-sec", str(pool_retry_sec),
            "--bridge-host", host, "--bridge-public-host", host,
            "--bridge-port", str(bridge_port), "--bridge-url-file", str(ready),
        ]
        if allow_partial:
            command.append("--allow-partial")
        if lifetime_file is not None:
            command.extend(["--lifetime-file", str(lifetime_file)])
        if timing:
            command.append("--phone-api-timing")
        if managed:
            command.extend(["--parent-pid", str(os.getpid())])
        with log_path.open("ab") as log:
            proc = subprocess.Popen(
                command, cwd=Path(__file__).resolve().parents[1], stdin=subprocess.DEVNULL,
                stdout=log, stderr=subprocess.STDOUT,
                env=bridge_environment(source),
                # CI starts the CLI in its own process group and kills that
                # group on startup timeout, before it knows the Bridge PID.
                start_new_session=not inherit_process_group,
            )
        try:
            deadline = time.monotonic() + ready_timeout_sec
            while time.monotonic() < deadline:
                if cancelled is not None and cancelled.is_set():
                    raise RuntimeError("MobileGym Bridge startup cancelled")
                if proc.poll() is not None:
                    raise RuntimeError(f"MobileGym Bridge exited during startup. See {log_path}")
                if ready.exists():
                    url = ready.read_text().strip()
                    if url and _check_endpoint_health(f"{url}/health"):
                        return proc, url
                time.sleep(0.1)
            raise TimeoutError(f"MobileGym Bridge startup timed out. See {log_path}")
        except BaseException:
            stop_remote_bridge(proc)
            raise


class EnvironmentManager:
    """Own the Bridge processes started by this WebUI."""

    def __init__(
        self,
        runs_dir: Path,
        ready_timeout_sec: int = DEFAULT_MOBILEGYM_READY_TIMEOUT_SEC,
        phone_api_url: str = "",
        phone_api_timing: bool = False,
    ):
        self.runs_dir = runs_dir
        self.ready_timeout_sec = ready_timeout_sec

        self._lock = threading.RLock()
        self._environments: dict[str, MobileGymEnvironment] = {}
        self.phone_api_url = phone_api_url or os.getenv("MOBILEGYM_PHONE_API_URL", "")
        self.phone_api_timing = phone_api_timing
        self._bridges: dict[str, subprocess.Popen] = {}

    @property
    def default_parallel_envs(self) -> int:
        return DEFAULT_MOBILEGYM_PARALLEL_ENVS

    def list_all(self) -> list[MobileGymEnvironment]:
        with self._lock:
            for env_id, proc in self._bridges.items():
                env = self._environments[env_id]
                if env.status == "running" and proc.poll() is not None:
                    self._set_environment(env, status="failed", message="Bridge exited", stopped_at=now_iso())
            return list(self._environments.values())

    def get(self, env_id: str) -> MobileGymEnvironment | None:
        """Get environment by ID."""
        with self._lock:
            return self._environments.get(env_id)

    def start_mobilegym(
        self,
        name: str,
        parallel_envs: int = DEFAULT_MOBILEGYM_PARALLEL_ENVS,
    ) -> MobileGymEnvironment:
        """Start a new MobileGym environment."""
        env_id = new_environment_id()
        env_dir = self.runs_dir / "environments" / env_id
        env_dir.mkdir(parents=True, exist_ok=True)

        log_path = env_dir / "mobilegym.log"
        proc, url = start_remote_bridge(
            phone_api_url=self.phone_api_url, parallel_envs=parallel_envs, log_path=log_path,
            ready_timeout_sec=self.ready_timeout_sec, timing=self.phone_api_timing, managed=True,
        )
        port = urllib.parse.urlsplit(url).port
        env = MobileGymEnvironment(
            id=env_id, name=name, endpoint=f"http://host.docker.internal:{port}",
            public_endpoint=url, bridge_port=port, status="running",
            created_at=now_iso(), started_at=now_iso(), log_path=str(log_path),
            parallel_envs=parallel_envs,
        )
        with self._lock:
            self._bridges[env_id] = proc
            self._environments[env_id] = env
        return env

    def stop(self, env_id: str) -> MobileGymEnvironment | None:
        """Stop a MobileGym environment."""
        with self._lock:
            env = self._environments.get(env_id)
            if env is None:
                return None
            if env.status == "stopped":
                return env
            if env.status == "stopping":
                raise RuntimeError("Bridge shutdown already in progress")
            env.status = "stopping"
            proc = self._bridges.get(env_id)
            env.message = "stopping bridge"
        try:
            if proc is not None:
                stop_remote_bridge(proc)
        except Exception as exc:
            self._set_environment(env, status="stop_failed", message=f"Retry stopping bridge: {exc}")
            raise
        with self._lock:
            self._bridges.pop(env_id, None)
            self._set_environment(env, status="stopped", stopped_at=now_iso(), message="")
        return env

    def delete(self, env_id: str) -> MobileGymEnvironment | None:
        """Delete a MobileGym environment."""
        env = self.stop(env_id)
        if env is None:
            return None
        with self._lock:
            removed = self._environments.pop(env_id, None)
        return removed if removed is not None else env

    def shutdown_all(self) -> None:
        """Shutdown all environments."""
        with self._lock:
            env_ids = list(self._environments.keys())
        for env_id in env_ids:
            self.stop(env_id)

    def environment_payload(self, env: MobileGymEnvironment) -> dict[str, Any]:
        """Convert environment to JSON payload."""
        payload = dc.asdict(env)
        payload["log_tail"] = tail_text(Path(env.log_path), LOG_TAIL_BYTES)
        return payload

    def _set_environment(self, env: MobileGymEnvironment, **updates: Any) -> None:
        """Update environment attributes (thread-safe)."""
        with self._lock:
            for key, value in updates.items():
                setattr(env, key, value)


def new_environment_id() -> str:
    """Generate a new environment ID."""
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S")
    return f"mg-{stamp}-{os.urandom(3).hex()}"


def now_iso() -> str:
    """Return current time in ISO format."""
    return datetime.now(timezone.utc).isoformat()


def tail_text(path: Path, max_bytes: int) -> str:
    """Read the tail of a file."""
    try:
        with path.open("rb") as handle:
            handle.seek(0, os.SEEK_END)
            size = handle.tell()
            handle.seek(max(0, size - max_bytes))
            return handle.read().decode("utf-8", errors="replace")
    except Exception:
        return ""


def append_log(path: Path, text: str) -> None:
    """Append text to log file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("a", encoding="utf-8") as handle:
        handle.write(text.rstrip() + "\n")


def wait_for_http_health(url: str, timeout_sec: int) -> None:
    """Wait for HTTP health endpoint to respond."""
    deadline = time.monotonic() + max(1, timeout_sec)
    last_error = ""
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as response:
                if 200 <= response.status < 300:
                    return
        except Exception as exc:
            last_error = str(exc)
        time.sleep(1)
    suffix = f": {last_error}" if last_error else ""
    raise RuntimeError(f"service did not become ready at {url}{suffix}")


def _check_endpoint_health(url: str, timeout: float = 2.0) -> bool:
    """Quick health check: returns True only if endpoint returns 2xx."""
    try:
        with urllib.request.urlopen(url, timeout=timeout) as response:
            return 200 <= response.status < 300
    except Exception:
        return False


def mobilegym_bridge_bind_host() -> str:
    """Resolve the host interface reachable through host.docker.internal."""
    configured = os.getenv("AICO_MOBILEGYM_BRIDGE_BIND_HOST", "").strip()
    if not configured and sys.platform != "linux":
        return "127.0.0.1"
    gateway = configured or subprocess.check_output(
        ["docker", "network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Gateway}}"],
        text=True, timeout=5,
    ).strip()
    try:
        address = ipaddress.ip_address(gateway)
    except ValueError as exc:
        raise RuntimeError(f"Docker bridge has no valid host gateway: {gateway!r}") from exc
    if not isinstance(address, ipaddress.IPv4Address) or address.is_unspecified:
        raise RuntimeError(f"Docker bridge has no usable IPv4 host gateway: {gateway!r}")
    return gateway
