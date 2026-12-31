"""First-install and renewal invariants, without Apple accounts or a physical phone."""
from __future__ import annotations

import asyncio
import hashlib
import io
import json
import os
import plistlib
import stat
import subprocess
import sys
import zipfile
from contextlib import ExitStack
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
    assert profile_expiry([profile(bundle="T.*")], "example.runner", "phone", now=now) > now
    for invalid in (profile(bundle="T.*", udid="other"), profile(bundle="T.*", development=False)):
        with pytest.raises(ValueError, match="No development"):
            profile_expiry([invalid], "example.runner", "phone", now=now)
    with pytest.raises(ValueError, match="expired"):
        profile_expiry([profile(bundle="T.*", delta=-1)], "example.runner", "phone", now=now)
    assert profile_expiry([profile(delta=-1), profile(delta=7)], "example.runner", "phone", now=now) > now
    assert profile_expiry([profile(bundle="T.example.*")], "example.runner", "phone", now=now) > now
    with pytest.raises(ValueError, match="expired"):
        profile_expiry([profile(delta=-1), profile(bundle="T.example.*", delta=30)], "example.runner", "phone", now=now)


@pytest.mark.parametrize("wildcard", [False, True])
def test_profile_expiry_excludes_other_signing_prefixes(wildcard):
    now = datetime.now(timezone.utc)

    def profile(prefix, days):
        app_id = "*" if wildcard else "example.runner"
        return SimpleNamespace(plist={
            "Entitlements": {"application-identifier": f"{prefix}.{app_id}", "get-task-allow": True},
            "TeamIdentifier": ["TEAM"], "ProvisionedDevices": ["phone"],
            "ExpirationDate": now + timedelta(days=days),
        })

    profiles = [profile("LEGACY", 1), profile("OTHER", 30)]
    assert profile_expiry(profiles, "example.runner", "phone", signing_identifier="LEGACY.example.runner",
                          team_id="TEAM", now=now) == now + timedelta(days=1)
    with pytest.raises(ValueError, match="Several signing prefixes"):
        profile_expiry(profiles, "example.runner", "phone", now=now)
    with pytest.raises(ValueError, match="No development"):
        profile_expiry(profiles, "example.runner", "phone", signing_identifier="LEGACY.example.runner",
                       team_id="OTHER", now=now)


@pytest.mark.parametrize("metadata", ["entitlements", "application_identifier", "team_suffix", "custom", "custom_shaped", "custom_shaped_without_metadata"])
@pytest.mark.parametrize("explicit", [False, True])
def test_installed_runner_uses_device_signing_identity(monkeypatch, metadata, explicit):
    now = datetime.now(timezone.utc)
    team = "TEAM123456"
    bundle = provision.RUNNER_PREFIX + (".custom" if metadata == "custom" else
                                       ".CUSTOM1234" if metadata.startswith("custom_shaped") else "." + team)
    info = {"CFBundleExecutable": "WebDriverAgentRunner-Runner"}
    if metadata == "entitlements":
        info["Entitlements"] = {"application-identifier": "LEGACY." + bundle,
                                "com.apple.developer.team-identifier": team}
    elif metadata in ("application_identifier", "custom_shaped"):
        info["ApplicationIdentifier"] = "LEGACY." + bundle

    class Proxy:
        def __init__(self, _): pass
        async def __aenter__(self): return self
        async def __aexit__(self, *_): pass
        async def get_apps(self, *, bundle_identifiers):
            assert bundle_identifiers == ([bundle] if explicit else None)
            return {bundle: info}

    class Profiles(Proxy):
        async def copy_all(self):
            identities = [("LEGACY", team, 1)]
            if metadata not in ("custom", "custom_shaped_without_metadata"):
                identities.append(("OTHER", "OTHER", 30))
            return [SimpleNamespace(plist={
                "Entitlements": {"application-identifier": prefix + "." + (bundle if metadata == "team_suffix" and prefix == "LEGACY" else "*"), "get-task-allow": True},
                "TeamIdentifier": [team], "ProvisionedDevices": ["phone"],
                "ExpirationDate": now + timedelta(days=days),
            }) for prefix, team, days in identities]

    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.installation_proxy", SimpleNamespace(InstallationProxyService=Proxy))
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.misagent", SimpleNamespace(MisagentService=Profiles))
    result = asyncio.run(provision.installed_runner(SimpleNamespace(udid="phone"),
                                                  bundle if explicit else "auto"))
    assert result == (bundle, now + timedelta(days=1))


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


@pytest.mark.parametrize("cryptex", [False, True])
def test_developer_image_preparation_refreshes_services_and_never_remounts_ready_device(monkeypatch, cryptex):
    mounted, opened, downloads = [], [], []
    fake_errors = SimpleNamespace(AlreadyMountedError=type("AlreadyMountedError", (Exception,), {}))

    class Rsd:
        peer_info = {"Services": {}}

        async def close(self):
            opened.append("close")

        async def connect(self):
            opened.append("connect")
            self.peer_info = {"Services": {"com.apple.dt.testmanagerd.remote": {"Port": 1},
                                           "com.apple.instruments.dtservicehub": {"Port": 2}}}

    class Mounter:
        def __init__(self, *, lockdown):
            self.rsd = lockdown
        async def __aenter__(self): return self
        async def __aexit__(self, *_): pass
        async def raise_if_cannot_mount(self): pass
        async def mount(self, *paths):
            mounted.append((self.rsd, paths, asyncio.get_running_loop()))

    class Cryptex:
        def __init__(self, rsd): self.rsd = rsd
        async def auto_install_ddi(self, *, restore_dir):
            mounted.append((self.rsd, restore_dir, asyncio.get_running_loop()))

    async def download(kind):
        downloads.append(kind)
        return "restore" if kind == "cryptex" else ["image", "manifest", "trustcache"]

    fake_module = SimpleNamespace(PersonalizedImageMounter=Mounter, uses_cryptex_image=lambda _: cryptex)
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.mobile_image_mounter", fake_module)
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.cryptexd", SimpleNamespace(CryptexdService=Cryptex))
    monkeypatch.setitem(sys.modules, "pymobiledevice3.exceptions", fake_errors)
    monkeypatch.setattr(provision, "_download_developer_image", download)
    rsd = Rsd()

    async def check():
        await ensure_developer_image(rsd)
        await ensure_developer_image(rsd)
        paths = Path("restore") if cryptex else tuple(Path(p) for p in ("image", "manifest", "trustcache"))
        assert mounted == [(rsd, paths, asyncio.get_running_loop())]

    asyncio.run(check())
    assert downloads == ["cryptex" if cryptex else "personalized"]
    assert opened == ["close", "connect"]


@pytest.mark.parametrize("force_kill", [False, True])
def test_developer_image_download_timeout_reaps_child(monkeypatch, force_kill):
    events = []

    class Download:
        returncode = None
        async def communicate(self):
            if not events:
                events.append("downloading")
                await asyncio.Event().wait()
            while self.returncode is None:
                await asyncio.sleep(0)
            events.append("reaped")
            return b"", b""
        def terminate(self):
            events.append("terminate")
            if not force_kill:
                self.returncode = -15
        def kill(self):
            events.append("kill")
            self.returncode = -9

    async def spawn(*args, **kwargs):
        return Download()

    monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
    monkeypatch.setattr(provision, "DDI_DOWNLOAD_STOP_TIMEOUT_SEC", 0.2)

    async def check():
        with pytest.raises(asyncio.TimeoutError):
            await asyncio.wait_for(provision._download_developer_image("personalized"), 0.05)
        # The same event loop remains usable after cancelling the blocking fetch.
        await asyncio.sleep(0)

    asyncio.run(check())
    assert events == ["downloading", "terminate", *(["kill"] if force_kill else []), "reaped"]


def test_developer_image_download_reaps_child_even_when_cleanup_is_cancelled(monkeypatch):
    started, terminating = asyncio.Event(), asyncio.Event()
    events = []

    class Download:
        returncode = None

        async def communicate(self):
            started.set()
            while self.returncode is None:
                await asyncio.sleep(0.01)
            events.append("reaped")
            return b"", b""

        def terminate(self):
            events.append("terminate")
            terminating.set()  # Model a child that needs the forced-stop fallback.

        def kill(self):
            events.append("kill")
            self.returncode = -9

    child = Download()

    async def spawn(*args, **kwargs): return child
    monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
    monkeypatch.setattr(provision, "DDI_DOWNLOAD_STOP_TIMEOUT_SEC", 0.05)

    async def check():
        task = asyncio.create_task(provision._download_developer_image("personalized"))
        await started.wait()
        task.cancel()
        await terminating.wait()
        task.cancel()  # The bridge shutdown may cancel an already-expiring setup.
        with pytest.raises(asyncio.CancelledError):
            await task
        assert child.returncode is not None

    asyncio.run(check())
    assert events == ["terminate", "kill", "reaped"]


@pytest.mark.parametrize("returncode", [0, 1])
def test_developer_image_download_reports_paths_or_failure(monkeypatch, returncode):
    class Download:
        async def communicate(self):
            return json.dumps(["image", "manifest", "trustcache"]).encode(), b"download refused"

    process = Download()
    process.returncode = returncode

    async def spawn(*args, **kwargs): return process
    monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
    if returncode:
        with pytest.raises(RuntimeError, match="download refused"):
            asyncio.run(provision._download_developer_image("personalized"))
    else:
        assert asyncio.run(provision._download_developer_image("personalized")) == ["image", "manifest", "trustcache"]


def test_blocking_ddi_child_is_cancelled_and_partial_cache_can_be_retried(tmp_path, monkeypatch):
    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setenv("USERPROFILE", str(tmp_path))
    package = tmp_path / "pymobiledevice3"
    (package / "services").mkdir(parents=True)
    (package / "__init__.py").write_text("")
    (package / "services/__init__.py").write_text("")
    (package / "common.py").write_text(
        "from pathlib import Path\ndef get_home_folder():\n    return Path(" + repr(str(tmp_path)) + ")\n"
    )
    # Reproduce the dependency's synchronous download and manifest cache check.
    (package / "services/mobile_image_mounter.py").write_text('''
import time
from pymobiledevice3.common import get_home_folder
def fetch_personalized_ddi():
    root = get_home_folder()
    cache = root / "Xcode_iOS_DDI_Personalized"
    manifest = cache / "BuildManifest.plist"
    if not (root / "started").exists():
        manifest.write_text("partial")
        (root / "started").touch()
        time.sleep(60)
    assert not manifest.exists(), "partial cache was reused"
    manifest.write_text("complete")
    return cache / "Image.dmg", manifest, cache / "Image.trustcache"
''')
    monkeypatch.setenv("PYTHONPATH", os.pathsep.join((str(tmp_path), str(Path(__file__).resolve().parents[1]))))
    children = []
    original_spawn = asyncio.create_subprocess_exec

    async def spawn(*args, **kwargs):
        child = await original_spawn(*args, **kwargs)
        children.append(child)
        return child

    monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)

    async def check():
        download = asyncio.create_task(provision._download_developer_image("personalized"))
        try:
            async def started():
                while not (tmp_path / "started").exists():
                    await asyncio.sleep(0.01)
            await asyncio.wait_for(started(), 10)
        finally:
            download.cancel()
            with pytest.raises(asyncio.CancelledError):
                await download
        assert children[0].returncode is not None
        paths = await asyncio.wait_for(provision._download_developer_image("personalized"), 10)
        assert Path(paths[1]).read_text() == "complete"
        assert not (Path(paths[1]).parent / ".aico-download-incomplete").exists()

    asyncio.run(check())


def test_legacy_runner_is_rejected_before_build_download_or_apple_sign_in(tmp_path, monkeypatch):
    from ios_device import prepare

    class Phone:
        product_version = "17.5"
        udid = "legacy-test-phone"
        async def __aenter__(self): return self
        async def __aexit__(self, *_): pass
        async def get_developer_mode_status(self): return True

    class Proxy:
        def __init__(self, _): pass
        async def __aenter__(self): return self
        async def __aexit__(self, *_): pass
        async def get_apps(self):
            return {provision.RUNNER_PREFIX: {"CFBundleExecutable": "WebDriverAgentRunner-Runner"}}

    async def phone(_): return Phone()
    monkeypatch.setattr(prepare, "phone", phone)
    monkeypatch.setattr(prepare, "DeviceLease", lambda udid: DeviceLease(udid, tmp_path))
    monkeypatch.setattr(prepare, "signer_binary", lambda: pytest.fail("legacy runner reached signer"))
    monkeypatch.setattr(prepare, "download_wda", lambda *_: pytest.fail("legacy runner reached download"))
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.amfi", SimpleNamespace(AmfiService=object))
    monkeypatch.setitem(sys.modules, "pymobiledevice3.services.installation_proxy", SimpleNamespace(InstallationProxyService=Proxy))
    with pytest.raises(ValueError, match="legacy WDA runner"):
        with ExitStack() as stack:
            asyncio.run(prepare.prepare(SimpleNamespace(udid=Phone.udid), stack))
    with DeviceLease(Phone.udid, tmp_path):
        pass  # A failed migration check must release the phone for normal use.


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
