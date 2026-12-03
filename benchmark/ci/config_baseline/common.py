"""Shared helpers for the Config Web baseline: containers, HTTP and results.

Every case runs against a throwaway container started from the benchmark
daemon image. The `daemon` binary in that image serves Config Web
(`daemon config-web`) and runs the configuration tests (`daemon config-test`),
so no other image is needed.
"""

from __future__ import annotations

import json
import re
import subprocess
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path

HERE = Path(__file__).resolve().parent
CONFIG_PATH = "/userdata/agent/agent.toml"
SECRET_PATTERN = re.compile(rb'(?m)^\s*(?:api_key|secret_key|secret_id)\s*=\s*"([^"$][^"]{11,})"')


def run(*args: str, input: bytes | None = None, check: bool = False, timeout: float = 120) -> subprocess.CompletedProcess:
    return subprocess.run(args, input=input, capture_output=True, check=check, timeout=timeout)


def secrets_in(config: bytes) -> set[bytes]:
    """Saved credentials, used only to look for leaks; never printed."""
    return set(SECRET_PATTERN.findall(config))


def js(raw: bytes) -> dict:
    try:
        value = json.loads(raw)
    except ValueError:
        return {}
    return value if isinstance(value, dict) else {}


@dataclass
class Container:
    """One Config Web instance. `container` is the PC (Launcher) profile;
    `board` is the board profile, which adds GET/PUT /api/config/backup."""

    name: str
    image: str
    profile: str
    seed: bytes
    env: dict[str, str] = field(default_factory=dict)
    base: str = ""

    def start(self, ready_timeout: float = 120) -> Container:
        run("docker", "rm", "-f", self.name)
        args = ["docker", "create", "--name", self.name, "--user", "root", "-p", "127.0.0.1::80",
                "--label", "aico-config-baseline=1", "--entrypoint", "sh"]
        for key, value in self.env.items():
            args += ["-e", f"{key}={value}"]
        run(*args, self.image, "/serve.sh", self.profile, check=True)
        run("docker", "cp", str(HERE / "serve.sh"), f"{self.name}:/serve.sh", check=True)
        run("docker", "cp", "-", f"{self.name}:/", input=tar_file("seed.toml", self.seed), check=True)
        run("docker", "start", self.name, check=True)
        port = run("docker", "port", self.name, "80", check=True).stdout.decode().split()[0].rsplit(":", 1)[-1]
        self.base = f"http://127.0.0.1:{port}"
        # The Agent takes ~20 s to start in a container (it waits for a frame
        # service that does not exist); until then the apply state is unknown.
        end = time.time() + ready_timeout
        while time.time() < end:
            try:
                state = js(self.http("GET", "/api/config/application", timeout=5)[2]).get("state")
            except OSError:
                state = None
            if state and state != "unavailable":
                return self
            time.sleep(2)
        logs = run("docker", "logs", "--tail", "30", self.name).stdout.decode(errors="replace")
        raise RuntimeError(f"{self.name} Config Web/Agent not ready after {ready_timeout:.0f}s\n{logs}")

    def remove(self) -> None:
        run("docker", "rm", "-f", self.name)

    def http(self, method: str, path: str, body=None, raw_body: bytes | None = None, timeout: float = 90):
        """Returns (status, headers, raw bytes)."""
        if raw_body is not None:
            data, ctype = raw_body, "application/toml"
        else:
            data, ctype = (None if body is None else json.dumps(body).encode()), "application/json"
        request = urllib.request.Request(self.base + path, data=data, method=method,
                                         headers={"Content-Type": ctype, "Origin": self.base})
        try:
            with urllib.request.urlopen(request, timeout=timeout) as response:
                return response.status, dict(response.headers), response.read()
        except urllib.error.HTTPError as error:
            return error.code, dict(error.headers), error.read()

    def api(self, method: str, path: str, body=None, timeout: float = 90):
        """JSON API call: returns (status, parsed body, raw bytes)."""
        status, _, raw = self.http(method, path, body, timeout=timeout)
        return status, js(raw), raw

    def config(self) -> dict:
        return self.api("GET", "/api/config")[1].get("config") or {}

    def patch(self, config: dict):
        return self.api("PATCH", "/api/config", {"config": config})

    def wait_applied(self, timeout: float = 60):
        end, body = time.time() + timeout, {}
        while time.time() < end:
            body = self.api("GET", "/api/config/application")[1]
            if body.get("state") in ("applied", "failed", "reboot_required"):
                break
            time.sleep(1)
        return body.get("state"), body

    def file(self, path: str = CONFIG_PATH) -> bytes:
        return run("docker", "exec", self.name, "cat", path, check=True).stdout

    def config_test(self, section: str, values: dict, text: str = "", audio_base64: str = "") -> dict:
        """The command Config Web runs for a test. PC Config Web only exposes
        model tests over HTTP, so STT/TTS go through the same command here.
        Only stdout is JSON; logs go to stderr."""
        body: dict = {"section": section, "values": values}
        if text:
            body["text"] = text
        if audio_base64:
            body["audio_base64"] = audio_base64
        proc = run("docker", "exec", "-i", self.name, "daemon", "config-test", "--format=json", "--stdin",
                   f"--section={section}", f"--config={CONFIG_PATH}", input=json.dumps(body).encode())
        parsed = js(proc.stdout)
        return parsed or {"ok": False, "error": "no JSON output: " + proc.stdout.decode(errors="replace")[:200]}


def tar_file(name: str, data: bytes) -> bytes:
    import io
    import tarfile

    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w") as archive:
        info = tarfile.TarInfo(name)
        info.size, info.mode = len(data), 0o600
        archive.addfile(info, io.BytesIO(data))
    return buffer.getvalue()


def first_detail(result: dict) -> str:
    first = (result.get("results") or [{}])[0]
    return f"{first.get('check')}={first.get('passed')} {str(first.get('detail') or result.get('error') or '')[:110]}"


KEY_ERROR = re.compile(
    r"\b40[13]\b|unauthori[sz]ed|authenticat|forbidden|access denied|permission denied|"
    r"invalid[^.]{0,30}(api[ _-]?key|token|secret|credential)|(api[ _-]?key|token|secret|credential)[^.]{0,30}(invalid|incorrect|expired|not found)|"
    r"secretid|signature|insufficient|balance|quota|billing|arrear|余额|欠费|额度",
    re.IGNORECASE,
)


def is_key_error(text: str) -> bool:
    """Provider replies that mean the saved credential is unusable (wrong,
    expired, out of credit) rather than that the code under test is broken."""
    return bool(KEY_ERROR.search(text or ""))


class Results:
    """Result tags:
    PASS   the check passed;
    FAIL   the check failed: a regression, fails the run;
    KNOWN  a failure that matches a tracked product bug (KNOWN_ISSUES in
           run.py)
           reported, does not fail the run, and shows as PASS once fixed;
    KEY    a failure of a case that needs a saved credential the key preflight
           found unusable; reported separately, does not count as a regression.
    """

    def __init__(self, known: dict[str, str], needs: dict[str, tuple[str, ...]] | None = None,
                 secrets: set[bytes] | None = None):
        self.known = known
        self.needs = needs or {}
        self.secrets = {s.decode(errors="ignore") for s in (secrets or set())}
        self.bad_keys: dict[str, str] = {}  # credential name -> provider error
        self.preflight: dict[str, str] = {}  # credential name -> "ok" or the error
        self.rows: list[dict] = []

    def scrub(self, text: str) -> str:
        """Never let a credential, or the masked tail some providers echo, reach
        the log, the artifact or the PR comment."""
        for secret in self.secrets:
            text = text.replace(secret, "***")
        return re.sub(r"\*{2,}[A-Za-z0-9_-]{1,12}", "***", text)

    def key_check(self, name: str, ok: bool, detail: str) -> None:
        detail = self.scrub(detail)
        if ok:
            self.preflight[name] = "ok"
        elif is_key_error(detail):
            self.preflight[name] = detail[:200]
            self.bad_keys[name] = detail[:200]
        else:
            # Not a credential problem: the cases themselves report it.
            self.preflight[name] = f"failed, not a key error: {detail[:160]}"
        print(f"[KEY  ] preflight {name}: {self.preflight[name]}", flush=True)

    def record(self, case_id: str, priority: str, name: str, passed, detail: str) -> None:
        detail = self.scrub(detail)
        bad = [k for k in self.needs.get(case_id, ()) if k in self.bad_keys]
        if passed:
            tag = "PASS"
        elif bad:
            tag, detail = "KEY", f"{detail} [needs the {', '.join(bad)} key, which the preflight found unusable]"
        elif case_id in self.known:
            tag, detail = "KNOWN", f"{detail} [known: {self.known[case_id]}]"
        else:
            tag = "FAIL"
        self.rows.append({"id": case_id, "priority": priority, "result": tag, "name": name, "detail": detail})
        print(f"[{tag:5}] {case_id} {name} :: {detail}", flush=True)

    def error(self, group: str, message: str) -> None:
        message = self.scrub(message)[:500]
        self.rows.append({"id": group, "priority": "P0", "result": "FAIL", "name": "case group crashed", "detail": message})
        print(f"[FAIL ] {group} case group crashed :: {message}", flush=True)

    def failed(self) -> bool:
        return any(row["result"] == "FAIL" for row in self.rows)
