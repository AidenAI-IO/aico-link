import httpx
import pytest

from ci.prepare_images import _matrix_environments, mobilegym_capacity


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


def test_prepare_probes_phone_service_without_sharing_key_with_daemon(monkeypatch, tmp_path):
    from ci import prepare_images

    calls = []

    class Capacity:
        def raise_for_status(self):
            pass

        def json(self):
            return {"available": 0, "capacity": 4}

    def get(url, **kwargs):
        assert kwargs["headers"]["Authorization"] == "Bearer service-key"
        calls.append(url)
        return Capacity()

    def build(command, **kwargs):
        assert "MOBILEGYM_API_KEY" not in kwargs["env"]
        assert "MOBILEGYM_PHONE_API_URL" not in kwargs["env"]
        calls.append("build")

    github_env = tmp_path / "github-env"
    monkeypatch.setenv("GITHUB_ENV", str(github_env))
    monkeypatch.setenv("MOBILEGYM_PHONE_API_URL", "https://example.org/phones/")
    monkeypatch.setenv("MOBILEGYM_API_KEY", "service-key")
    monkeypatch.setattr(prepare_images.httpx, "get", get)
    monkeypatch.setattr(prepare_images.subprocess, "run", build)
    for env in ["mobilegym", "isolated"]:
        prepare_images.prepare_images(matrix_json='{"include":[{"environment":"' + env + '"}]}',
                                      daemon_image="daemon", daemon_dockerfile="Dockerfile")
    assert github_env.read_text().splitlines() == ["BENCHMARK_MOBILEGYM_CAPACITY=4"]
    assert calls == ["https://example.org/phones/v1/capacity", "build", "build"]


def test_only_mobilegym_requires_phone_configuration_before_build(monkeypatch):
    from ci import prepare_images

    monkeypatch.delenv("MOBILEGYM_PHONE_API_URL", raising=False)
    monkeypatch.setattr(prepare_images.subprocess, "run", lambda *a, **kw: pytest.fail("unexpected build"))
    with pytest.raises(ValueError, match="MOBILEGYM_PHONE_API_URL"):
        prepare_images.prepare_images(matrix_json='{"include":[{"environment":"mobilegym"}]}',
                                      daemon_image="daemon", daemon_dockerfile="Dockerfile")


def test_mixed_job_builds_daemon_without_phone_configuration(monkeypatch):
    from ci import prepare_images

    monkeypatch.delenv("MOBILEGYM_PHONE_API_URL", raising=False)
    builds = []
    monkeypatch.setattr(prepare_images.subprocess, "run", lambda command, **kw: builds.append(command))
    prepare_images.prepare_images(
        matrix_json='{"include":[{"environment":"mobilegym"},{"environment":"isolated"}]}',
        daemon_image="daemon", daemon_dockerfile="Dockerfile",
    )
    assert builds


@pytest.mark.parametrize("body", [
    b"unavailable", b"[]", b'{"capacity":0,"available":0}',
    b'{"capacity":true,"available":1}', b'{"capacity":2}', b'{"capacity":2,"available":3}',
])
def test_invalid_capacity_cannot_create_a_phone_pool(monkeypatch, body):
    def get(url, **kwargs):
        return httpx.Response(200, content=body, request=httpx.Request("GET", url))

    monkeypatch.setattr(httpx, "get", get)
    with pytest.raises(ValueError, match="MobileGym"):
        mobilegym_capacity("https://example.org", "service-key")


def test_capacity_recovers_after_disconnect_and_warns_on_fixture_drift(monkeypatch, capsys):
    from ci import prepare_images

    attempts = iter([httpx.ConnectError("reconnecting"), {"capacity": 2, "available": 1, "scroll_lab_sha256": "changed"}])

    def get(url, **kwargs):
        result = next(attempts)
        if isinstance(result, Exception):
            raise result
        return httpx.Response(200, json=result, request=httpx.Request("GET", url))

    monkeypatch.setattr(prepare_images.time, "sleep", lambda _: None)
    monkeypatch.setattr(httpx, "get", get)
    assert mobilegym_capacity("http://phone", "service") == 2
    assert "::warning::" in capsys.readouterr().out
