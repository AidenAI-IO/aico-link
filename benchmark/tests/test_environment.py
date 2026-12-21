import json
import threading

import pytest

from runner import environment


def test_mobilegym_bridge_bind_uses_docker_gateway_on_linux(monkeypatch):
    captured = {}
    monkeypatch.delenv("AICO_MOBILEGYM_BRIDGE_BIND_HOST", raising=False)
    monkeypatch.setattr(environment.sys, "platform", "linux")

    def inspect(cmd, text=False, timeout=None):
        captured["cmd"] = cmd
        captured["timeout"] = timeout
        return "172.19.0.1\n"

    monkeypatch.setattr(environment.subprocess, "check_output", inspect)

    assert environment.mobilegym_bridge_bind_host() == "172.19.0.1"
    assert captured["cmd"] == [
        "docker", "network", "inspect", "bridge", "--format",
        "{{(index .IPAM.Config 0).Gateway}}",
    ]
    assert captured["timeout"] == 5


def test_mobilegym_bridge_bind_is_loopback_on_docker_desktop(monkeypatch):
    monkeypatch.delenv("AICO_MOBILEGYM_BRIDGE_BIND_HOST", raising=False)
    monkeypatch.setattr(environment.sys, "platform", "darwin")
    monkeypatch.setattr(
        environment.subprocess,
        "check_output",
        lambda *args, **kwargs: pytest.fail("Docker gateway lookup is Linux-only"),
    )

    assert environment.mobilegym_bridge_bind_host() == "127.0.0.1"


def test_mobilegym_bridge_bind_rejects_all_interfaces_override(monkeypatch):
    monkeypatch.setenv("AICO_MOBILEGYM_BRIDGE_BIND_HOST", "0.0.0.0")

    with pytest.raises(RuntimeError, match="no usable IPv4 host gateway"):
        environment.mobilegym_bridge_bind_host()


@pytest.mark.parametrize("managed", [True, False])
def test_remote_bridge_releases_phone_without_docker(tmp_path, monkeypatch, managed):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    released = []
    attempts = []

    class PhoneAPI(BaseHTTPRequestHandler):
        def do_GET(self):
            assert self.path == "/health"
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"api_version":1,"commit":"ac12345"}')

        def do_POST(self):
            assert self.path == "/v1/sessions"
            assert self.headers["Authorization"] == "Bearer service-key"
            self.rfile.read(int(self.headers["Content-Length"]))
            attempts.append(self.path)
            if len(attempts) > 1:
                self.send_response(429)
                self.end_headers()
                return
            self.send_response(201)
            self.end_headers()
            self.wfile.write(b'{"id":"one","token":"session-key"}')

        def do_DELETE(self):
            released.append((self.path, self.headers["Authorization"]))
            self.send_response(204)
            self.end_headers()

    monkeypatch.setenv("MOBILEGYM_API_KEY", "service-key")
    monkeypatch.setenv("AICO_MOBILEGYM_BRIDGE_BIND_HOST", "127.0.0.1")
    with ThreadingHTTPServer(("127.0.0.1", 0), PhoneAPI) as api:
        thread = threading.Thread(target=api.serve_forever, daemon=True)
        thread.start()
        manager = environment.EnvironmentManager(
            runs_dir=tmp_path, phone_api_url=f"http://127.0.0.1:{api.server_port}", ready_timeout_sec=10,
        )
        try:
            if not managed:
                lifetime = tmp_path / "launch"
                proc, url = environment.start_remote_bridge(
                    phone_api_url=manager.phone_api_url, parallel_envs=2, log_path=tmp_path / "bridge.log",
                    ready_timeout_sec=10, lifetime_file=lifetime, allow_partial=True,
                )
                try:
                    from runner.webui import read_environment_bridge_concurrency
                    assert len(attempts) == 2 and read_environment_bridge_concurrency(url) == 1
                    lifetime.unlink()
                    assert proc.wait(timeout=8) == 0
                    assert released == [("/v1/sessions/one", "Bearer session-key")]
                finally:
                    environment.stop_remote_bridge(proc)
                return
            env = manager.start_mobilegym("remote", parallel_envs=1)
            assert manager.list_all() == [env]
            assert env.status == "running"
            from runner.platform import read_environment_health
            assert read_environment_health(env.public_endpoint)["mobilegym_commit"] == "ac12345"
            manager.stop(env.id)
            assert not environment._check_endpoint_health(env.public_endpoint + "/health")
            assert released == [("/v1/sessions/one", "Bearer session-key")]
            payload = json.dumps(manager.environment_payload(env))
            assert "service-key" not in payload and "session-key" not in payload
        finally:
            manager.shutdown_all()
            api.shutdown()
            thread.join(timeout=2)


def test_failed_stop_keeps_bridge_for_retry(tmp_path, monkeypatch):
    manager = environment.EnvironmentManager(tmp_path)
    proc = object()
    monkeypatch.setattr(environment, "start_remote_bridge", lambda **kw: (proc, "http://localhost:1234"))
    env = manager.start_mobilegym("phone")
    stopped = []

    def stop(bridge):
        stopped.append(bridge)
        if len(stopped) == 1:
            raise OSError("busy")

    monkeypatch.setattr(environment, "stop_remote_bridge", stop)
    with pytest.raises(OSError, match="busy"):
        manager.stop(env.id)
    assert env.status == "stop_failed"
    assert manager.stop(env.id).status == "stopped"
    assert stopped == [proc, proc]
