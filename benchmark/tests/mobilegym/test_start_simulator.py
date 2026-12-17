import pytest

from mobilegym import standalone
from mobilegym.scripts import start_simulator


@pytest.mark.parametrize("failed", [False, True])
def test_private_service_tears_down_even_after_partial_start(monkeypatch, tmp_path, failed):
    monkeypatch.delenv("MOBILEGYM_PHONE_API_URL", raising=False)
    monkeypatch.setattr(standalone, "service_directory", lambda: tmp_path)
    commands = []

    def run(command, *, env, **kwargs):
        assert env["MOBILEGYM_CAPACITY"] == "3" and env["MOBILEGYM_PORT"] == "0"
        commands.append(command)
        if "up" in command and failed:
            raise RuntimeError("failed startup")

    monkeypatch.setattr(standalone.subprocess, "run", run)
    monkeypatch.setattr(standalone.subprocess, "check_output", lambda *a, **kw: "127.0.0.1:19090")
    with pytest.raises(RuntimeError, match="failed startup" if failed else "bridge crashed"):
        with standalone.phone_service("", 3) as (url, key):
            assert url == "http://127.0.0.1:19090"
            assert key and key not in commands[0]
            raise RuntimeError("bridge crashed")
    up, down = commands
    assert up[:up.index("up")] == down[:down.index("down")]


def test_configured_service_never_falls_back_to_private(monkeypatch):
    monkeypatch.setenv("MOBILEGYM_PHONE_API_URL", "https://phone.example")
    monkeypatch.delenv("MOBILEGYM_API_KEY", raising=False)
    monkeypatch.setattr(standalone, "service_directory", lambda: pytest.fail("unexpected checkout"))
    with pytest.raises(ValueError, match="MOBILEGYM_API_KEY"):
        with standalone.phone_service("", 1):
            pass


def test_bridge_request_timeout_default_covers_mobilegym_reset_retries():
    args = start_simulator.build_parser().parse_args([])

    assert args.bridge_request_timeout_sec >= 180
