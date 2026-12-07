"""Shared helpers for the Config Web live tests: containers, HTTP and results.

Every case runs against a throwaway container. The Agent's `daemon` binary
serves Config Web (`daemon config-web`) and runs the configuration tests
(`daemon config-test`); CI builds it from the checkout and mounts it into a
stock Python image, so no image is built.
"""

from __future__ import annotations

import json
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path

HERE = Path(__file__).resolve().parent
CONFIG_PATH = "/userdata/agent/agent.toml"
# Shortest credential value that is scrubbed and checked for leaks. One
# threshold for both, so nothing is scrubbed that the leak check ignores. A
# shorter value would also match ordinary words in logs.
MIN_SECRET_LEN = 4
# Values of credential fields (names ending in key, secret, token or
# secret_id), MIN_SECRET_LEN+ characters, excluding ${...} placeholders.
SECRET_PATTERN = re.compile(
    rb'(?m)^\s*\w*(?:key|secret|token|secret_id)\s*=\s*"([^"$][^"]{%d,})"' % (MIN_SECRET_LEN - 1), re.IGNORECASE)


class ContainerStartError(RuntimeError):
    """A container did not become ready. The message is the result detail; the
    Docker log excerpt is kept apart so it never reaches results.json."""

    def __init__(self, message: str, logs: str):
        super().__init__(message)
        self.logs = logs


def run(*args: str, input: bytes | None = None, check: bool = False, timeout: float = 120) -> subprocess.CompletedProcess:
    proc = subprocess.run(args, input=input, capture_output=True, timeout=timeout)
    if check and proc.returncode:
        stderr = proc.stderr.decode(errors="replace").strip()[-200:]
        raise RuntimeError(f"{' '.join(args[:2])} failed ({proc.returncode}): {stderr}")
    return proc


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
    binary: str = ""  # host path of a linux `daemon` binary to mount; else the image's own
    base: str = ""

    def start(self, ready_timeout: float = 120) -> Container:
        run("docker", "rm", "-f", self.name)
        args = ["docker", "create", "--name", self.name, "--user", "root", "-p", "127.0.0.1::80",
                "--label", "aico-config-web-live=1", "--entrypoint", "sh"]
        for key, value in self.env.items():
            args += ["-e", f"{key}={value}"]
        if self.binary:
            args += ["-v", f"{self.binary}:/usr/local/bin/daemon:ro"]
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
        raise ContainerStartError(f"{self.name} Config Web/Agent not ready after {ready_timeout:.0f}s", logs)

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

    def provider_test(self, section: str, values: dict, text: str = "", audio_base64: str = "") -> dict:
        """A test that should reach the provider and succeed: model and decision
        over Config Web HTTP, STT/TTS through config-test. One retry when the
        failure looks transient (timeout, 5xx, rate limit), never for a key error."""
        result: dict = {}
        for attempt in range(2):
            if section in ("model", "decision"):
                result = self.api("POST", "/api/config/test", {"section": section, "values": values})[1]
            else:
                result = self.config_test(section, values, text=text, audio_base64=audio_base64)
            reason = error_text(result)
            if result.get("ok") is True or attempt or is_key_error(reason) or not TRANSIENT.search(reason):
                return result
            time.sleep(3)
        return result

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


TRANSIENT = re.compile(r"timeout|timed out|deadline|\b5\d\d\b|\b429\b|rate.?limit|connection (reset|refused)|EOF|temporar", re.IGNORECASE)


def error_text(result: dict) -> str:
    """Every failure detail of a config test, unshortened."""
    parts = [str(r.get("detail") or "") for r in result.get("results") or [] if not r.get("passed")]
    return " | ".join(parts or [str(result.get("error") or "")])[:400]


def rejected_for_auth(result: dict) -> bool:
    """A wrong-key test passes only when the provider rejected the key, not on
    a timeout or any other failure."""
    return result.get("ok") is False and is_key_error(error_text(result))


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
           run.py); reported, does not fail the run, and shows as PASS once fixed;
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
        self.probes: dict[str, dict] = {}  # credential name -> preflight response, reused by cases
        self.rows: list[dict] = []

    def scrub(self, text: str) -> str:
        """Never let a credential, or the masked tail some providers echo, reach
        the log, the artifact or the PR comment."""
        # Longest first: a shorter credential can be a prefix of a longer one,
        # and replacing it first would leave the rest of the longer one.
        for secret in sorted(self.secrets, key=len, reverse=True):
            text = text.replace(secret, "***")
        return re.sub(r"\*{2,}[A-Za-z0-9_-]{1,12}", "***", text)

    def key_check(self, name: str, result: dict, label: str) -> None:
        self.probes[name] = result
        ok = result.get("ok") is True
        detail = self.scrub(f"{label}: {error_text(result)}")
        if ok:
            self.preflight[name] = "ok"
        elif is_key_error(detail):
            self.preflight[name] = detail[:200]
            self.bad_keys[name] = detail[:200]
        else:
            # Not a credential problem: the cases themselves report it.
            self.preflight[name] = f"failed, not a key error: {detail[:160]}"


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
        self.rows.append({"id": case_id, "result": tag, "name": name, "detail": detail})
        if tag == "FAIL":  # the rest is in the summary and results.json
            print(f"{tag:4} {case_id} {name}: {detail}", flush=True)

    def error(self, group: str, trace: str, logs: str = "") -> None:
        """Record a crashed group. The trace and any container log excerpt go
        to stderr only; the detail is the exception line."""
        trace = self.scrub(trace)
        print(trace, file=sys.stderr, flush=True)
        if logs:
            print(self.scrub(logs), file=sys.stderr, flush=True)
        message = (trace.strip().splitlines() or ["unknown error"])[-1][:300]  # the exception itself
        self.rows.append({"id": group, "result": "FAIL", "name": "case group crashed", "detail": message})
        print(f"FAIL {group} case group crashed: {message}", flush=True)

    def failed(self) -> bool:
        return any(row["result"] == "FAIL" for row in self.rows)
