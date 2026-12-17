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


def test_managed_remote_bridge_releases_phone_without_docker(tmp_path, monkeypatch):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    released = []

    class PhoneAPI(BaseHTTPRequestHandler):
        def do_POST(self):
            assert self.path == "/v1/sessions"
            assert self.headers["Authorization"] == "Bearer service-key"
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
            env = manager.start_mobilegym("remote", parallel_envs=1)
            assert manager.list_all() == [env]
            assert env.status == "running" and not env.web_url
            assert environment._check_endpoint_health(env.public_endpoint + "/health")
            manager.stop(env.id)
            assert not environment._check_endpoint_health(env.public_endpoint + "/health")
            assert released == [("/v1/sessions/one", "Bearer session-key")]
            payload = json.dumps(manager.environment_payload(env))
            assert "service-key" not in payload and "session-key" not in payload
        finally:
            manager.shutdown_all()
            api.shutdown()
            thread.join(timeout=2)
