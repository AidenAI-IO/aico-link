"""Host access for the launcher behind one injectable object.

Every subprocess, HTTP probe, port check, and process-signal call the launcher
makes goes through :class:`System`, so tests can substitute a fake and run the
whole lifecycle without Docker, adb, or the network.
"""

from __future__ import annotations

import json
import os
import shlex
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Callable, Mapping, Sequence

from runner import environment as runner_environment
from runner.adb_android_environment import pid_alive, terminate_pid
from runner.environment import append_log
from runner.environment_endpoint import EnvironmentEndpoint

from .net import PROXY_VARIABLES


def runs_module(command_line: str, module: str) -> bool:
    """True when command_line is a ``python ... -m <module>`` invocation."""
    tokens = command_line.split()
    return bool(module) and any(
        token == "-m" and index + 1 < len(tokens) and tokens[index + 1] == module
        for index, token in enumerate(tokens)
    )


class ProcessQueryError(RuntimeError):
    """The process identity could not be checked; its exit is not confirmed."""


class System:
    """Real host implementation; tests override individual methods."""

    def __init__(self) -> None:
        self._bridge_procs: dict[int, subprocess.Popen] = {}

    # -- commands -----------------------------------------------------------

    def run(
        self,
        args: Sequence[str],
        *,
        timeout: float | None = 60,
        cwd: Path | None = None,
        env: Mapping[str, str] | None = None,
    ) -> subprocess.CompletedProcess:
        """Run a command and capture text output; never raises for exit codes."""
        args = [str(arg) for arg in args]
        try:
            return subprocess.run(
                args,
                capture_output=True,
                text=True,
                errors="replace",
                timeout=timeout,
                cwd=str(cwd) if cwd else None,
                env=dict(env) if env is not None else None,
                check=False,
            )
        except FileNotFoundError:
            return subprocess.CompletedProcess(args, 127, "", f"{args[0]}: command not found")
        except subprocess.TimeoutExpired:
            return subprocess.CompletedProcess(args, 124, "", f"{args[0]}: timed out after {timeout}s")
        except OSError as exc:
            return subprocess.CompletedProcess(args, 126, "", f"{args[0]}: {exc}")

    def run_logged(
        self,
        args: Sequence[str],
        log_path: Path,
        *,
        cwd: Path | None = None,
        env: Mapping[str, str] | None = None,
        should_stop: Callable[[], bool] | None = None,
    ) -> int:
        """Run a long command, streaming stdout and stderr into log_path."""
        args = [str(arg) for arg in args]
        log_path.parent.mkdir(parents=True, exist_ok=True)
        with log_path.open("ab") as log:
            try:
                proc = subprocess.Popen(
                    args,
                    stdout=log,
                    stderr=subprocess.STDOUT,
                    stdin=subprocess.DEVNULL,
                    cwd=str(cwd) if cwd else None,
                    env=dict(env) if env is not None else None,
                )
            except OSError as exc:
                log.write(f"{args[0]}: {exc}\n".encode())
                return 127
            while proc.poll() is None:
                if should_stop is not None and should_stop():
                    proc.terminate()
                    try:
                        proc.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait()
                    return -1
                time.sleep(0.25)
            return int(proc.returncode)

    def which(self, name: str) -> str:
        return shutil.which(name) or ""

    def platform(self) -> str:
        """sys.platform of the host: darwin, linux, or win32."""
        return sys.platform

    def open_console(self, args: Sequence[str], *, cwd: Path) -> None:
        """Open interactive setup without capturing sign-in input or output in logs."""
        if sys.platform == "win32":
            subprocess.Popen(list(args), cwd=str(cwd), creationflags=subprocess.CREATE_NEW_CONSOLE)
        elif sys.platform == "darwin":
            import shlex
            command = "cd " + shlex.quote(str(cwd)) + " && " + shlex.join(args)
            result = self.run(["osascript", "-e", "on run argv", "-e", 'tell application "Terminal" to do script (item 1 of argv)',
                               "-e", "end run", command], timeout=15)
            if result.returncode:
                raise RuntimeError("Cannot open Terminal for iPhone setup. Run python -m ios_device.prepare manually.")
        else:
            raise RuntimeError("Interactive iPhone setup requires Windows or macOS.")

    def wait_for_exit(self, pid: int, module: str, timeout: float) -> bool:
        deadline = self.monotonic() + timeout
        while True:
            try:
                if not self.process_runs_module(pid, module):
                    return True
            except ProcessQueryError:
                pass  # Retry transient query failures without assuming exit.
            if self.monotonic() >= deadline:
                return False
            self.sleep(0.2)

    # -- network ------------------------------------------------------------

    def public_ghcr_tags(self, repository: str) -> list[str]:
        """List public tags with an anonymous pull token, without reading Docker credentials."""
        token_url = f"https://ghcr.io/token?service=ghcr.io&scope=repository:{repository}:pull"
        with urllib.request.urlopen(token_url, timeout=5) as response:
            auth = json.load(response)
        if not isinstance(auth, dict) or not auth.get("token"):
            raise ValueError("No anonymous pull token available.")
        url = f"https://ghcr.io/v2/{repository}/tags/list"
        headers = {"Authorization": f"Bearer {auth['token']}"}
        tags = []
        last = ""
        while True:
            query = urllib.parse.urlencode({"n": 100, "last": last} if last else {"n": 100})
            request = urllib.request.Request(f"{url}?{query}", headers=headers)
            with urllib.request.urlopen(request, timeout=5) as response:
                body = json.load(response)
                link = response.headers.get("Link", "")
            if not isinstance(body, dict) or "tags" not in body:
                raise ValueError("Invalid registry tag list.")
            page = body["tags"] or []
            if not isinstance(page, list) or not all(isinstance(tag, str) for tag in page):
                raise ValueError("Invalid registry tag list.")
            tags.extend(page)
            if not page or 'rel="next"' not in link:
                return tags
            # Use the registry cursor, never forward authorization to a link URL.
            if page[-1] == last:
                raise ValueError("Registry tag pagination did not advance.")
            last = page[-1]

    def http_status(self, url: str, timeout: float = 2.0) -> int:
        """Return the HTTP status for url, or 0 when nothing answered."""
        request = urllib.request.Request(url, method="GET")
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        try:
            with opener.open(request, timeout=timeout) as response:
                return int(response.status)
        except urllib.error.HTTPError as exc:
            return int(exc.code)
        except Exception:
            return 0

    def post_json(
        self, url: str, payload: Any, *, headers: Mapping[str, str] | None = None, timeout: float = 10.0
    ) -> int:
        """POST a JSON body to a local bridge; returns the HTTP status, or 0 when nothing answered."""
        request = urllib.request.Request(
            url,
            data=json.dumps(payload).encode("utf-8"),
            method="POST",
            headers={"Content-Type": "application/json", **dict(headers or {})},
        )
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        try:
            with opener.open(request, timeout=timeout) as response:
                response.read()
                return int(response.status)
        except urllib.error.HTTPError as exc:
            return int(exc.code)
        except Exception:
            return 0

    def read_health(self, endpoint: str, timeout: float = 5.0) -> dict[str, Any]:
        """Read an environment bridge /health payload (raises on failure).

        Unlike runner.platform.read_environment_health this ignores host proxy
        variables: bridges are local, and a proxy would answer for them.
        """
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with opener.open(EnvironmentEndpoint(endpoint).health, timeout=timeout) as response:
            payload = json.loads(response.read().decode("utf-8"))
        if isinstance(payload, dict) and isinstance(payload.get("data"), dict):
            return payload["data"]
        return payload if isinstance(payload, dict) else {}

    def port_free(self, port: int) -> bool:
        """True when nothing listens on 127.0.0.1:port and it can be bound."""
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            probe.settimeout(0.3)
            if probe.connect_ex(("127.0.0.1", int(port))) == 0:
                return False
        try:
            with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
                sock.bind(("127.0.0.1", int(port)))
        except OSError:
            return False
        return True

    def tcp_reachable(self, host: str, port: int, timeout: float = 2.0) -> bool:
        try:
            with socket.create_connection((host, int(port)), timeout=timeout):
                return True
        except OSError:
            return False

    def free_port(self) -> int:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
            sock.bind(("127.0.0.1", 0))
            return int(sock.getsockname()[1])

    def bridge_bind_host(self) -> str:
        """Host interface that containers reach through host.docker.internal."""
        return runner_environment.mobilegym_bridge_bind_host()

    # -- processes ----------------------------------------------------------

    def start_process(
        self,
        args: Sequence[str],
        *,
        cwd: Path,
        log_path: Path,
        env: Mapping[str, str] | None = None,
    ) -> int:
        """Start a detached host process with stdout and stderr appended to log_path.

        The process gets its own session, so it outlives the launcher and a
        Ctrl+C in the launcher's terminal does not reach it.
        """
        args = [str(arg) for arg in args]
        append_log(log_path, "$ " + " ".join(args))
        popen_kwargs: dict[str, Any] = {}
        if os.name == "posix":
            popen_kwargs["start_new_session"] = True
        elif sys.platform == "win32":
            popen_kwargs["creationflags"] = subprocess.CREATE_NEW_PROCESS_GROUP
        with log_path.open("ab") as log:
            proc = subprocess.Popen(
                args,
                cwd=str(cwd),
                stdout=log,
                stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL,
                env=dict(env) if env is not None else None,
                **popen_kwargs,
            )
        self._bridge_procs[proc.pid] = proc
        return int(proc.pid)

    def pid_command(self, pid: int) -> str:
        """Return the command line, or '' when gone; failed Windows queries raise."""
        if pid <= 0:
            return ""
        proc = self._bridge_procs.get(pid)
        if proc is not None and proc.poll() is not None:
            self._bridge_procs.pop(pid, None)
            return ""
        if sys.platform == "win32":
            if proc is not None:
                return subprocess.list2cmdline(proc.args)
            result = self.run(
                ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
                 "$ErrorActionPreference = 'Stop'; "
                 f"$process = Get-CimInstance Win32_Process -Filter 'ProcessId = {pid}'; "
                 "if ($null -eq $process) { 'null' } else { "
                 "@{command_line = $process.CommandLine} | ConvertTo-Json -Compress }"],
                timeout=5,
            )
            if result.returncode == 0:
                try:
                    info = json.loads(result.stdout)
                    if info is None:
                        return ""
                    command = info.get("command_line")
                    if isinstance(command, str) and command.strip():
                        return command.strip()
                except (ValueError, AttributeError):
                    pass
            raise ProcessQueryError(f"Cannot confirm whether process {pid} has exited. Retry stopping the instance.")
        if not pid_alive(pid):
            return ""
        proc_cmdline = Path(f"/proc/{pid}/cmdline")
        if proc_cmdline.exists():
            try:
                return shlex.join(arg.decode(errors="replace") for arg in proc_cmdline.read_bytes().split(b"\0") if arg)
            except OSError:
                return ""
        result = self.run(["ps", "-ww", "-o", "command=", "-p", str(pid)], timeout=5)
        return result.stdout.strip() if result.returncode == 0 else ""

    def process_runs_module(self, pid: int, module: str) -> bool:
        """True while pid is still a ``python -m <module>`` process (pids are recycled)."""
        return runs_module(self.pid_command(pid), module)

    def process_uses_stop_file(self, pid: int, module: str, stop_file: Path) -> bool:
        """Verify the per-start identity before force-stopping a recovered bridge."""
        command = self.pid_command(pid)
        if not runs_module(command, module):
            return False
        try:
            tokens = shlex.split(command, posix=sys.platform != "win32")
        except ValueError:
            return False
        tokens = [token.strip('"') for token in tokens]
        return any(token == "--stop-file" and index + 1 < len(tokens)
                   and tokens[index + 1] == str(stop_file) for index, token in enumerate(tokens))

    def terminate(self, pid: int, wait_sec: float = 5.0) -> None:
        """SIGTERM pid, then SIGKILL it when it has not exited after wait_sec."""
        proc = self._bridge_procs.pop(pid, None)
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=wait_sec)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
            return
        if sys.platform == "win32":
            self.run(["taskkill.exe", "/PID", str(pid), "/F"], timeout=wait_sec)
        else:
            terminate_pid(pid, wait_sec=wait_sec)

    # -- MobileGym ----------------------------------------------------------

    def ensure_mobilegym_image(
        self,
        image: str,
        log_path: Path,
        *,
        repo_root: Path,
        build_args: Mapping[str, str],
        should_stop: Callable[[], bool] | None = None,
    ) -> None:
        extra_args: list[str] = []
        if any(name in build_args for name in PROXY_VARIABLES):
            # Proxies on the host's loopback are rewritten to host.docker.internal,
            # which a Linux build only resolves with an explicit host entry.
            extra_args = ["--add-host", "host.docker.internal:host-gateway"]
        runner_environment.ensure_mobilegym_image(
            image,
            True,
            log_path,
            repo_root=repo_root,
            extra_build_args=build_args,
            extra_args=extra_args,
            stop_requested=should_stop,
        )

    def resolve_mobilegym_commit(self, repo_root: Path) -> str:
        return runner_environment.resolve_mobilegym_source(repo_root).commit

    # -- time ---------------------------------------------------------------

    def monotonic(self) -> float:
        return time.monotonic()

    def sleep(self, seconds: float) -> None:
        time.sleep(seconds)

    def environ(self) -> Mapping[str, str]:
        return os.environ
