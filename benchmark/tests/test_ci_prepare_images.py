import pytest

from ci.prepare_images import _matrix_environments


def test_matrix_environments_finds_selected_environment_types() -> None:
    assert _matrix_environments(
        '{"include":['
        '{"id":"memory","environment":"isolated"},'
        '{"id":"mobilegym","environment":"mobilegym"}'
        "]}"
    ) == {"isolated", "mobilegym"}


@pytest.mark.parametrize("matrix_json", ["{}", '{"include":{}}', "not-json"])
def test_matrix_environments_rejects_invalid_matrix(matrix_json: str) -> None:
    with pytest.raises(ValueError, match="matrix"):
        _matrix_environments(matrix_json)


def test_prepare_probes_phone_service_without_sharing_key_with_daemon(monkeypatch):
    from ci import prepare_images

    calls = []

    class Capacity:
        def raise_for_status(self):
            pass

        def json(self):
            return {"available": 2}

    def get(url, **kwargs):
        assert kwargs["headers"]["Authorization"] == "Bearer service-key"
        calls.append(url)
        return Capacity()

    def build(command, **kwargs):
        assert "MOBILEGYM_API_KEY" not in kwargs["env"]
        calls.append("build")

    monkeypatch.setenv("MOBILEGYM_PHONE_API_URL", "https://example.org/phones/")
    monkeypatch.setenv("MOBILEGYM_API_KEY", "service-key")
    monkeypatch.setattr(prepare_images.httpx, "get", get)
    monkeypatch.setattr(prepare_images.subprocess, "run", build)
    for env in ["mobilegym", "isolated"]:
        prepare_images.prepare_images(matrix_json='{"include":[{"environment":"' + env + '"}]}',
                                      daemon_image="daemon", daemon_dockerfile="Dockerfile")
    assert calls == ["https://example.org/phones/v1/capacity", "build", "build"]
