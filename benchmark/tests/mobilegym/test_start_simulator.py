import pytest

from mobilegym.scripts import start_simulator


@pytest.mark.parametrize("missing", ["MOBILEGYM_PHONE_API_URL", "MOBILEGYM_API_KEY"])
def test_bridge_rejects_incomplete_phone_service_configuration(monkeypatch, capsys, missing):
    monkeypatch.setenv("MOBILEGYM_PHONE_API_URL", "http://phone")
    monkeypatch.setenv("MOBILEGYM_API_KEY", "service-key")
    monkeypatch.delenv(missing)
    monkeypatch.setattr(start_simulator.signal, "signal", lambda *_: None)
    assert start_simulator.main([]) == 2
    assert missing in capsys.readouterr().err
