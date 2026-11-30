"""First-install and renewal invariants, without Apple accounts or a physical phone."""
from __future__ import annotations

import asyncio
import hashlib
import io
import plistlib
import stat
import subprocess
import sys
import zipfile
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace

import pytest

from ios_device import provision
from ios_device.provision import DeviceLease, choose_runner, ensure_developer_image, profile_expiry, unpack_wda


def test_runner_selection_preserves_explicit_ids_and_refuses_ambiguity():
    prefix = provision.RUNNER_PREFIX
    apps = {prefix + ".TEAM1": {"CFBundleExecutable": "WebDriverAgentRunner-Runner"},
            "unrelated": {"CFBundleExecutable": "WebDriverAgentRunner-Runner"}}
    assert choose_runner(apps) == prefix + ".TEAM1"
    assert choose_runner(apps, "unrelated") == "unrelated"
    apps[prefix + ".TEAM2"] = apps[prefix + ".TEAM1"]
    with pytest.raises(ValueError, match="Several"):
        choose_runner(apps)
    with pytest.raises(ValueError, match="not installed"):
        choose_runner({})


def test_renewal_does_not_accept_another_device_or_an_expired_profile():
    now = datetime.now(timezone.utc)

    def profile(bundle="T.example.runner", udid="phone", delta=1, development=True):
        return SimpleNamespace(plist={"Entitlements": {"application-identifier": bundle,
                                                       "get-task-allow": development},
                                      "ProvisionedDevices": [udid],
                                      "ExpirationDate": (now + timedelta(days=delta)).replace(tzinfo=None)})

    with pytest.raises(ValueError, match="expired"):
        profile_expiry([profile(delta=-1), profile(udid="other", delta=365), profile(development=False)],
                       "example.runner", "phone", now=now)
    with pytest.raises(ValueError, match="No development"):
        profile_expiry([profile(bundle="T.*")], "example.runner", "phone", now=now)
    assert profile_expiry([profile(delta=-1), profile(delta=7)], "example.runner", "phone", now=now) > now
    assert profile_expiry([profile(bundle="T.example.*")], "example.runner", "phone", now=now) > now
    with pytest.raises(ValueError, match="expired"):
        profile_expiry([profile(delta=-1), profile(bundle="T.example.*", delta=30)], "example.runner", "phone", now=now)


def test_wda_download_checks_hash_before_replacing_cache(tmp_path, monkeypatch):
    cached = tmp_path / f"wda-{provision.WDA_VERSION}.zip"
    cached.write_bytes(b"old")
    monkeypatch.setattr(provision.urllib.request, "urlopen", lambda *a, **k: io.BytesIO(b"corrupt"))
    with pytest.raises(ValueError, match="checksum"):
        provision.download_wda(tmp_path)
    assert cached.read_bytes() == b"old"
    assert not list(tmp_path.glob("*.download"))
    payload = b"verified download"
    monkeypatch.setattr(provision, "WDA_SHA256", hashlib.sha256(payload).hexdigest())
    monkeypatch.setattr(provision.urllib.request, "urlopen", lambda *a, **k: io.BytesIO(payload))
    assert provision.download_wda(tmp_path).read_bytes() == payload
    monkeypatch.setattr(provision.urllib.request, "urlopen", lambda *a, **k: pytest.fail("valid cache downloaded again"))
    assert provision.download_wda(tmp_path) == cached


@pytest.mark.parametrize("bad_path,mode", [("../escape", 0), ("/absolute", 0),
    ("WebDriverAgentRunner-Runner.app/../../escape", 0), ("C:\\escape", 0),
    ("WebDriverAgentRunner-Runner.app/link", stat.S_IFLNK | 0o777)])
def test_wda_unpack_refuses_paths_outside_the_bundle(tmp_path, bad_path, mode):
    archive = tmp_path / "archive.zip"
    with zipfile.ZipFile(archive, "w") as bundle:
        info = zipfile.ZipInfo(bad_path)
        info.external_attr = mode << 16
        bundle.writestr(info, b"payload")
    with pytest.raises(ValueError, match="Unsafe"):
        unpack_wda(archive, tmp_path / "out")
    assert not (tmp_path / "escape").exists()


def test_wda_unpack_retains_test_code_and_frameworks(tmp_path):
    archive = tmp_path / "wda.zip"
    prefix = "WebDriverAgentRunner-Runner.app/"
    with zipfile.ZipFile(archive, "w") as bundle:
        bundle.writestr(prefix + "Info.plist", plistlib.dumps({"CFBundleExecutable": "WebDriverAgentRunner-Runner"}))
        bundle.writestr(prefix + "PlugIns/WebDriverAgentRunner.xctest/WebDriverAgentRunner", b"test code")
        bundle.writestr(prefix + "PlugIns/WebDriverAgentRunner.xctest/Frameworks/Lib.framework/Lib", b"library")
        bundle.writestr(prefix + "PlugIns/WebDriverAgentRunner.xctest.dSYM/symbols", b"debug")
    app = unpack_wda(archive, tmp_path / "out")
    assert (app / "PlugIns/WebDriverAgentRunner.xctest/Frameworks/Lib.framework/Lib").read_bytes() == b"library"
    assert not list(app.rglob("*.dSYM"))


def test_setup_lease_excludes_other_processes_and_is_released_after_failure(tmp_path):
    code = "from ios_device.provision import DeviceLease; import sys; DeviceLease('phone', sys.argv[1]).__enter__()"
    with pytest.raises(RuntimeError):
        with DeviceLease("phone", tmp_path):
            result = subprocess.run([sys.executable, "-c", code, str(tmp_path)], capture_output=True)
            assert result.returncode != 0 and b"another Aico process" in result.stderr
            raise RuntimeError("cancel setup")
    result = subprocess.run([sys.executable, "-c", code, str(tmp_path)], capture_output=True)
    assert result.returncode == 0, result.stderr


def test_developer_image_preparation_refreshes_services_and_never_remounts_ready_device(monkeypatch):
    mounted, opened = [], []
    fake_module = SimpleNamespace(auto_mount=None)
    fake_errors = SimpleNamespace(AlreadyMountedError=type("AlreadyMountedError", (Exception,), {}))

    class Rsd:
        peer_info = {"Services": {}}

        async def close(self):
            opened.append("close")

        async def connect(self):
            opened.append("connect")
            self.peer_info = {"Services": {"com.apple.dt.testmanagerd.remote": {"Port": 1},
                                           "com.apple.instruments.dtservicehub": {"Port": 2}}}

    async def mount(rsd):
        mounted.append(rsd)

    fake_module.auto_mount = mount
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.mobile_image_mounter", fake_module)
    monkeypatch.setitem(sys.modules, "pymobiledevice3.exceptions", fake_errors)
    rsd = Rsd()
    asyncio.run(ensure_developer_image(rsd))
    asyncio.run(ensure_developer_image(rsd))
    assert mounted == [rsd] and opened == ["close", "connect"]


def test_install_verifies_actual_runner_after_installation(tmp_path, monkeypatch):
    from ios_device.prepare import install
    events = []
    profile = tmp_path / "profile"
    profile.write_bytes(b"signed profile")

    class Profiles:
        def __init__(self, _): pass
        async def __aenter__(self): return self
        async def __aexit__(self, *_): pass
        async def install(self, file): events.append(file.read())

    class Proxy(Profiles):
        async def install_from_local(self, app, *, developer):
            assert developer
            events.append(app)

    async def readback(lockdown, requested):
        events.append(requested)
        raise ValueError("device did not accept runner")

    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.installation_proxy", SimpleNamespace(InstallationProxyService=Proxy))
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.misagent", SimpleNamespace(MisagentService=Profiles))
    monkeypatch.setattr(provision, "installed_runner", readback)
    with pytest.raises(ValueError, match="did not accept"):
        asyncio.run(install(object(), tmp_path / "wda.app", {"profile": str(profile), "bundle_id": "signed.runner"}))
    assert events == [b"signed profile", tmp_path / "wda.app", "signed.runner"]
