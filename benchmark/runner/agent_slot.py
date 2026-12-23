"""Job-scoped Docker containers, used only under an exclusive worker lease."""

from __future__ import annotations

import concurrent.futures
import json
import os
import shutil
import subprocess
import tempfile
import time
from contextlib import contextmanager, nullcontext
from pathlib import Path

from runner import webui
from runner.worker_slots import claim_slot


POOL_ENV = "BENCHMARK_AGENT_POOL_DIR"
SUBNETS_ENV = "BENCHMARK_AGENT_SUBNETS"
ISOLATED_SLOTS_ENV = "BENCHMARK_ISOLATED_SLOTS"
START_DIR_ENV = "BENCHMARK_AGENT_START_DIR"
MAX_COLD_STARTS = 6


@contextmanager
def agent_pool(run_id_prefix: str):
    # A fresh namespace per batch also separates gate retries. Retain the
    # workflow prefix so its cancellation and stale-resource sweeps still work.
    # Actions also clears RUNNER_TEMP between jobs after uncatchable exits.
    with tempfile.TemporaryDirectory(prefix=f"aico-benchmark-agent-{run_id_prefix}-",
                                     dir=os.getenv("RUNNER_TEMP") or None) as directory:
        root = Path(directory)
        try:
            yield directory
        finally:
            # Also remove partial creates and projects left by killed workers.
            with concurrent.futures.ThreadPoolExecutor(max_workers=8) as executor:
                futures = [
                    executor.submit(webui.stop_daemon_project, slot.name, timeout=120)
                    for slot in root.iterdir() if slot.is_dir()
                ]
                for future in futures:
                    future.result()


class AgentSlot:
    """One attempt's ownership of a container and its private network."""

    def __init__(self, directory: str, key: str, agent_marker: Path | None, subnet: str = ""):
        root = Path(directory)
        self.project = f"{root.name}-{key}"
        self.path = root / self.project
        self.ready = self.path / "stopped"
        self.marker = agent_marker
        self.subnet = subnet
        self.container = ""
        self.attach: subprocess.Popen | None = None
        self.started = False

    def start(self, daemon_log: Path, *, image: str, config_dir: Path, log_path: Path, **settings) -> int:
        started = time.monotonic()
        self.path.mkdir(exist_ok=True)
        # Consume the handoff before touching the bind mount. A crashed
        # worker never leaves behind a reusable ID for a live container.
        if self.ready.exists():
            self.container = self.ready.read_text()
            self.ready.unlink()
        if self.marker is not None:
            self.marker.write_text(self.project, encoding="utf-8")

        config = self.path / "config"
        if config.exists():
            shutil.rmtree(config)
        shutil.copytree(config_dir, config)
        env = webui.daemon_compose_env(image=image, **settings)
        task_env = {key: env.get(key, "") for key in (
            "AICO_ENVIRONMENT_BRIDGE_MODE", "AICO_BENCHMARK_TASK_ID", "AICO_DEVICE_TYPE",
            "AICO_BENCHMARK_LOCAL_PHONE_BRIDGE", "AICO_BENCHMARK_REALTIME_TEXT",
            "AICO_BENCHMARK_MOCK_TOOLS", "NO_PROXY", "no_proxy",
        )}
        # A headless attempt can follow a mock on this same container.
        # Explicitly clear any endpoint inherited from the runner.
        task_env["ENVIRONMENT_BRIDGE_ENDPOINT"] = settings.get("environment_bridge_endpoint", "")
        task_env["HTTPS_PROXY"] = env["AICO_BENCHMARK_REALTIME_HTTPS_PROXY"]
        (config / ".slot-env.json").write_text(json.dumps(task_env), encoding="utf-8")

        # Creating networks in a burst also stalls unrelated Docker calls.
        # Only cold starts compete for permits across the three pools.
        start_dir = os.getenv(START_DIR_ENV)
        queued = time.monotonic()
        permit = claim_slot(Path(start_dir), MAX_COLD_STARTS) if start_dir and not self.container else nullcontext()
        with permit as acquired:
            if acquired:
                webui.append_log(log_path, f"cold_start_wait={time.monotonic() - queued:.3f}s")
            return self._launch(image, config, daemon_log, log_path, started)

    def _launch(self, image: str, config: Path, daemon_log: Path, log_path: Path, started: float) -> int:
        reused = bool(self.container)
        if not reused:
            env = webui.daemon_compose_env(image=image, host_port=0, config_dir=config)
            env["ENVIRONMENT_BRIDGE_ENDPOINT"] = ""
            override = webui.BENCHMARK_DOCKER_DIR / "docker-compose.agent-slot.yml"
            command = webui.daemon_compose_command("-f", str(override), project=self.project)
            if self.subnet:
                env["BENCHMARK_AGENT_SUBNET"] = self.subnet
                command.extend(["-f", str(webui.BENCHMARK_DOCKER_DIR / "docker-compose.agent-subnet.yml")])
            webui.run_logged_command(
                [*command, "create", "--no-build", "--force-recreate", "daemon"], log_path, env=env,
            )
            self.container = subprocess.check_output(
                [*command, "ps", "--all", "-q", "daemon"], env=env, text=True, timeout=120,
            ).strip()
            if not self.container:
                raise RuntimeError("Compose did not create the Agent container")

        # Attach before starting PID 1, so even immediate boot errors are
        # captured without replaying any earlier attempt's logs.
        with daemon_log.open("wb") as log:
            self.attach = subprocess.Popen(
                ["docker", "start", "--attach", self.container], stdout=log, stderr=subprocess.STDOUT,
            )
        deadline = time.monotonic() + 120
        delay = 0.1
        while self.attach.poll() is None and time.monotonic() < deadline:
            port = subprocess.check_output([
                "docker", "inspect", "--format",
                '{{if .State.Running}}{{range index .NetworkSettings.Ports "8080/tcp"}}{{.HostPort}}{{end}}{{end}}',
                self.container,
            ], text=True, timeout=120).strip()
            if port:
                self.started = True
                webui.append_log(log_path, f"container {self.container} reused={reused} "
                                 f"start_elapsed={time.monotonic() - started:.3f}s")
                return int(port)
            time.sleep(delay)
            delay = min(1.0, delay * 2)
        raise RuntimeError("Agent container failed to publish port 8080, see daemon.log")

    def stop(self) -> None:
        # An incomplete start or unexpected exit must be destroyed. Only a
        # confirmed stop with a closed log stream may publish a handoff.
        if self.started and self.attach is not None and self.attach.poll() is None:
            subprocess.run(
                ["docker", "stop", "--time", "90", self.container], check=True, timeout=120,
                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
            )
            if self.attach.wait(timeout=30) == 0:
                # The worker keeps its own snapshot for skill fingerprints.
                # Do not leave credentials in the idle slot. Publish the
                # complete ID atomically in case the worker is killed here.
                shutil.rmtree(self.path / "config")
                pending = self.path / "handoff"
                pending.write_text(self.container)
                if self.marker is not None:
                    self.marker.unlink()
                pending.replace(self.ready)
                return
        webui.stop_daemon_project(self.project, timeout=120)
        if self.marker is not None:
            self.marker.unlink(missing_ok=True)
