"""Pinned WDA artifacts and provisioning metadata; no Apple credentials live here."""
from __future__ import annotations

import asyncio
import hashlib
import json
import os
import plistlib
import re
import shutil
import stat
import sys
import tempfile
import urllib.request
import zipfile
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath

WDA_VERSION = "16.15.3"
WDA_URL = f"https://github.com/appium/WebDriverAgent/releases/download/v{WDA_VERSION}/WebDriverAgentRunner-Runner.zip"
WDA_SHA256 = "2176793538d902f6b1e61291e9997f68d306541f222ea715d256a7c6ce9d4fc5"
RUNNER_PREFIX = "io.aiden.aico.WebDriverAgentRunner.xctrunner"
RENEW_BEFORE_DAYS = 2
MAX_ARCHIVE_BYTES = 200 * 1024 * 1024
DDI_DOWNLOAD_STOP_TIMEOUT_SEC = 5


class DeviceLease:
    """One Aico setup/probe/controller per device, including across Launcher processes."""

    def __init__(self, udid, directory=None):
        root = Path(directory) if directory else Path.home() / ".cache/aico-ios/locks"
        root.mkdir(mode=0o700, parents=True, exist_ok=True)
        self.path = root / hashlib.sha256(udid.encode()).hexdigest()
        self.handle = None

    def __enter__(self):
        handle = self.path.open("a+b")
        try:
            if os.name == "nt":
                import msvcrt
                if not handle.seek(0, 2):
                    handle.write(b"0")
                    handle.flush()
                handle.seek(0)
                msvcrt.locking(handle.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl
                fcntl.flock(handle.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as exc:
            handle.close()
            raise ValueError("This iPhone is being prepared or controlled by another Aico process. Finish setup or stop that instance first.") from exc
        self.handle = handle
        return self

    def __exit__(self, *_):
        self.handle.close()


def runner_candidates(apps):
    return sorted(bundle for bundle, info in apps.items()
                  if (bundle == RUNNER_PREFIX or bundle.startswith(RUNNER_PREFIX + "."))
                  and info.get("CFBundleExecutable") == "WebDriverAgentRunner-Runner")


def choose_runner(apps, requested="auto"):
    if requested != "auto":
        if requested not in apps:
            raise ValueError("The configured WDA runner is not installed. Run Prepare / renew iPhone first.")
        return requested
    candidates = runner_candidates(apps)
    if not candidates:
        raise ValueError("WDA is not installed. Run Prepare / renew iPhone; no Mac is required.")
    if len(candidates) != 1:
        raise ValueError("Several Aico WDA runners are installed. Select an explicit runner bundle ID.")
    return candidates[0]


def profile_expiry(profiles, bundle_id, udid, *, signing_identifier=None, team_id=None, now=None):
    """Use a matching device development profile, preferring an exact App ID."""
    prefix = None
    if signing_identifier:
        prefix, _, signed_bundle = signing_identifier.partition(".")
        if not prefix or signed_bundle != bundle_id:
            raise ValueError("The installed WDA signing identity does not match its bundle ID.")
    candidates = []
    for profile in profiles:
        data = profile.plist
        entitlements = data.get("Entitlements", {})
        identifier = entitlements.get("application-identifier", "")
        profile_prefix, _, app_id = identifier.partition(".")
        if not profile_prefix or (prefix and profile_prefix != prefix):
            continue
        if team_id and team_id not in data.get("TeamIdentifier", []):
            continue
        matches = app_id in (bundle_id, "*") or (app_id.endswith(".*") and bundle_id.startswith(app_id[:-1]))
        if (matches and entitlements.get("get-task-allow") is True
                and udid in data.get("ProvisionedDevices", [])):
            expiry = data.get("ExpirationDate")
            if isinstance(expiry, datetime):
                expiry = expiry.replace(tzinfo=timezone.utc) if expiry.tzinfo is None else expiry
                candidates.append((profile_prefix, expiry, app_id == bundle_id))
    if not prefix and len({candidate[0] for candidate in candidates}) > 1:
        raise ValueError("Several signing prefixes match this WDA runner. Its signing identity cannot be confirmed; prepare / renew it with the original Apple team.")
    expiries = [expiry for _, expiry, exact in candidates if exact] or [expiry for _, expiry, _ in candidates]
    if not expiries:
        raise ValueError("No development provisioning profile matches this WDA runner and iPhone. Prepare / renew it with the original Apple team.")
    expiry = max(expiries)
    if expiry <= (now or datetime.now(timezone.utc)):
        raise ValueError(f"WDA signing expired at {expiry.isoformat()}. Run Prepare / renew iPhone.")
    return expiry


def download_wda(cache: Path):
    cache.mkdir(parents=True, exist_ok=True)
    destination = cache / f"wda-{WDA_VERSION}.zip"
    if destination.is_file() and hashlib.sha256(destination.read_bytes()).hexdigest() == WDA_SHA256:
        return destination
    fd, name = tempfile.mkstemp(dir=cache, suffix=".download")
    try:
        digest, size = hashlib.sha256(), 0
        with os.fdopen(fd, "wb") as output, urllib.request.urlopen(WDA_URL, timeout=60) as response:
            while chunk := response.read(1024 * 1024):
                size += len(chunk)
                if size > MAX_ARCHIVE_BYTES:
                    raise ValueError("WDA download is too large")
                digest.update(chunk)
                output.write(chunk)
        if digest.hexdigest() != WDA_SHA256:
            raise ValueError("WDA checksum does not match the pinned release")
        os.replace(name, destination)
    finally:
        Path(name).unlink(missing_ok=True)
    return destination


def unpack_wda(archive: Path, destination: Path):
    """Reject traversal and links; retain executable bits when unpacking on macOS."""
    with zipfile.ZipFile(archive) as bundle:
        if sum(entry.file_size for entry in bundle.infolist()) > MAX_ARCHIVE_BYTES:
            raise ValueError("Unpacked WDA is too large")
        for entry in bundle.infolist():
            path = PurePosixPath(entry.filename)
            mode = entry.external_attr >> 16
            if (path.is_absolute() or ".." in path.parts or "\\" in entry.filename or ":" in entry.filename
                    or stat.S_ISLNK(mode) or not path.parts or path.parts[0] != "WebDriverAgentRunner-Runner.app"):
                raise ValueError("Unsafe path in WDA archive")
            if any(part.endswith(".dSYM") for part in path.parts):
                continue
            target = destination.joinpath(*path.parts)
            if entry.is_dir():
                target.mkdir(parents=True, exist_ok=True)
            else:
                target.parent.mkdir(parents=True, exist_ok=True)
                with bundle.open(entry) as source, target.open("wb") as output:
                    shutil.copyfileobj(source, output)
                if mode & 0o111:
                    target.chmod(0o755)
    app = destination / "WebDriverAgentRunner-Runner.app"
    info = plistlib.loads((app / "Info.plist").read_bytes())
    if info.get("CFBundleExecutable") != "WebDriverAgentRunner-Runner":
        raise ValueError("The download is not a WDA device runner")
    if not (app / "PlugIns/WebDriverAgentRunner.xctest/WebDriverAgentRunner").is_file():
        raise ValueError("The WDA test bundle is missing")
    return app


async def installed_runner(lockdown, requested="auto"):
    from pymobiledevice3.services.installation_proxy import InstallationProxyService
    from pymobiledevice3.services.misagent import MisagentService

    async with InstallationProxyService(lockdown) as proxy:
        apps = await proxy.get_apps(bundle_identifiers=None if requested == "auto" else [requested])
    bundle_id = choose_runner(apps, requested)
    info = apps[bundle_id]
    if info.get("CFBundleExecutable") != "WebDriverAgentRunner-Runner":
        raise ValueError("The selected application is not a WebDriverAgent test runner.")
    entitlements = info.get("Entitlements") or {}
    signing_identifier = entitlements.get("application-identifier")
    identifier = info.get("ApplicationIdentifier") or ""
    if not signing_identifier and identifier.endswith("." + bundle_id):
        signing_identifier = identifier
    team_id = entitlements.get("com.apple.developer.team-identifier")
    suffix = bundle_id.removeprefix(RUNNER_PREFIX + ".")
    async with MisagentService(lockdown) as profiles:
        installed_profiles = await profiles.copy_all()
    if not team_id and not signing_identifier and re.fullmatch(r"[A-Z0-9]{10}", suffix):
        # Helper-created runners have an exact development profile for this
        # bundle and team. A custom suffix alone is not signing metadata.
        for profile in installed_profiles:
            data = profile.plist
            rights = data.get("Entitlements", {})
            if (suffix in data.get("TeamIdentifier", []) and rights.get("get-task-allow") is True
                    and lockdown.udid in data.get("ProvisionedDevices", [])
                    and rights.get("application-identifier", "").partition(".")[2] == bundle_id):
                team_id = suffix
                break
    expiry = profile_expiry(installed_profiles, bundle_id, lockdown.udid,
                            signing_identifier=signing_identifier, team_id=team_id)
    return bundle_id, expiry


async def _download_developer_image(kind):
    """Isolate the dependency's synchronous network/cache work from the USB loop."""
    process = await asyncio.create_subprocess_exec(
        sys.executable, "-m", "ios_device.ddi", kind,
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
    )
    try:
        stdout, stderr = await process.communicate()
    finally:
        # Cancelling a thread would leave its download running, and asyncio.run
        # would wait for it on exit. A child can be stopped and reaped instead.
        if process.returncode is None:
            try:
                process.terminate()
            except ProcessLookupError:
                pass
            # Shutdown can cancel setup again while it is already expiring.
            # Keep cleanup in this task and preserve the original stop deadline.
            deadline = asyncio.get_running_loop().time() + DDI_DOWNLOAD_STOP_TIMEOUT_SEC
            while True:
                try:
                    await asyncio.wait_for(process.communicate(), max(0, deadline - asyncio.get_running_loop().time()))
                    break
                except asyncio.CancelledError:
                    continue
                except asyncio.TimeoutError:
                    try:
                        process.kill()
                    except ProcessLookupError:
                        pass
                    # Drain pipes as well as reaping the child; waiting alone
                    # can hang if a verbose child filled a pipe before stopping.
                    while True:
                        try:
                            await process.communicate()
                            break
                        except asyncio.CancelledError:
                            continue
                    break
    if process.returncode:
        detail = stderr.decode("utf-8", errors="replace").strip()[-2000:]
        raise RuntimeError(f"Developer image download failed: {detail}")
    return json.loads(stdout)


async def ensure_developer_image(rsd):
    def ready():
        services = (rsd.peer_info or {}).get("Services", {})
        return all(name in services for name in ("com.apple.dt.testmanagerd.remote", "com.apple.instruments.dtservicehub"))

    if ready():
        return
    from pymobiledevice3.exceptions import AlreadyMountedError
    from pymobiledevice3.services.mobile_image_mounter import PersonalizedImageMounter, uses_cryptex_image

    try:
        # Both upstream DDI paths fetch synchronously. Download in a child, but
        # keep every mounter, cryptex and RSD operation on this owning loop.
        if uses_cryptex_image(rsd):
            from pymobiledevice3.services.cryptexd import CryptexdService

            async with PersonalizedImageMounter(lockdown=rsd) as mounter:
                await mounter.raise_if_cannot_mount()
            restore_dir = await _download_developer_image("cryptex")
            await CryptexdService(rsd).auto_install_ddi(restore_dir=Path(restore_dir))
        else:
            paths = await _download_developer_image("personalized")
            async with PersonalizedImageMounter(lockdown=rsd) as mounter:
                await mounter.mount(*(Path(path) for path in paths))
    except AlreadyMountedError:
        pass
    # The service list was captured before mounting; refresh it before XCTest lookup.
    for _ in range(20):
        await rsd.close()
        await rsd.connect()
        if ready():
            return
        await asyncio.sleep(0.5)
    raise RuntimeError("The developer image mounted but XCTest is unavailable. Unlock the iPhone, check Developer Mode, and reconnect.")
