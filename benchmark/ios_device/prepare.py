"""First installation and renewal on Windows/macOS, with Apple sign-in in a local console."""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from contextlib import ExitStack

from .provision import RUNNER_PREFIX, DeviceLease, download_wda, runner_candidates, unpack_wda


async def phone(udid=None):
    from pymobiledevice3.lockdown import create_using_usbmux
    from pymobiledevice3.usbmux import list_devices

    devices = [device for device in await list_devices() if device.is_usb]
    if udid:
        devices = [device for device in devices if device.serial == udid]
    if len(devices) != 1:
        raise ValueError("Connect one iPhone by USB, or select its device ID before preparing it.")
    print("Unlock the iPhone and tap Trust This Computer if asked.", flush=True)
    return await create_using_usbmux(serial=devices[0].serial, autopair=True, connection_type="USB")


def signer_binary():
    override = os.environ.get("AICO_WDA_SIGNER")
    if override:
        executable = Path(override).expanduser().resolve()
        if not executable.is_file():
            raise ValueError("AICO_WDA_SIGNER does not point to a signing helper")
        return executable
    manifest = Path(__file__).parent / "signer/Cargo.toml"
    name = "aico-wda-sign.exe" if os.name == "nt" else "aico-wda-sign"
    executable = manifest.parent / "target/release" / name
    if not shutil.which("cargo"):
        raise ValueError("Install the Rust toolchain from https://rustup.rs (with Windows C++ build tools), or set AICO_WDA_SIGNER to a built aico-wda-sign executable. No Mac or Xcode is required.")
    print("Building the pinned local signing helper (cached after the first build).", flush=True)
    subprocess.run(["cargo", "build", "--release", "--locked", "--manifest-path", str(manifest)], check=True)
    return executable


async def install(lockdown, app, metadata):
    from pymobiledevice3.services.installation_proxy import InstallationProxyService
    from pymobiledevice3.services.misagent import MisagentService
    from .provision import installed_runner

    async with MisagentService(lockdown) as profiles:
        with Path(metadata["profile"]).open("rb") as profile:
            await profiles.install(profile)
    print("Installing WDA. Keep the iPhone unlocked.", flush=True)
    async with InstallationProxyService(lockdown) as proxy:
        await proxy.install_from_local(app, developer=True)
    # Read the device back; signing-helper success alone is not an installed runner.
    return await installed_runner(lockdown, metadata["bundle_id"])


async def prepare(args, stack):
    from pymobiledevice3.services.amfi import AmfiService
    from pymobiledevice3.services.installation_proxy import InstallationProxyService

    async with await phone(args.udid) as lockdown:
        version = tuple(int(part) for part in lockdown.product_version.split(".")[:2])
        minimum = (17, 0) if sys.platform == "darwin" else (17, 4)
        if version < minimum:
            raise ValueError(f"USB setup on this host requires iOS {minimum[0]}.{minimum[1]} or later for its developer tunnel.")
        udid = lockdown.udid
        stack.enter_context(DeviceLease(udid))
        if not await lockdown.get_developer_mode_status():
            await AmfiService(lockdown).reveal_developer_mode_option_in_ui()
            print("On the iPhone, enable Settings > Privacy & Security > Developer Mode. Restart and confirm it on the phone, then run Prepare / renew iPhone again.")
            return 2
        async with InstallationProxyService(lockdown) as proxy:
            candidates = runner_candidates(await proxy.get_apps())
        if len(candidates) > 1:
            raise ValueError("Several Aico runners are installed. Keep the intended runner and select its original signing team; automatic renewal is ambiguous.")
        if candidates == [RUNNER_PREFIX]:
            raise ValueError(
                "The legacy WDA runner has no signing-team suffix and cannot be renewed by this helper. "
                "Your installed app is preserved. Select its explicit bundle ID in Launcher to keep using it, "
                "and renew with its original signing tool. To migrate, remove only that runner on the iPhone "
                "yourself, then run Prepare / renew iPhone to install a team-specific runner. "
                "After migration, set WebDriverAgent runner to auto in Launcher before clicking Check."
            )
        device_name = lockdown.all_values.get("DeviceName", "iPhone")
    signer = signer_binary()
    archive = download_wda(args.state_dir / "ios-setup/artifacts")
    # Work and signed profiles are temporary; retain no signing material in the repository.
    with tempfile.TemporaryDirectory(prefix="aico-wda-") as directory:
        work = Path(directory)
        app = unpack_wda(archive, work)
        result = work / "signed.json"
        command = [str(signer), "--app", str(app), "--udid", udid, "--device-name", device_name,
                   "--result", str(result)]
        if candidates:
            command += ["--expected-runner", candidates[0]]
        if args.anisette_url:
            command += ["--anisette-url", args.anisette_url]
        print("Use your own Apple ID. Free development profiles usually expire in 7 days; run this same flow to renew. Other development certificates will not be revoked.", flush=True)
        # Inherit this console only. No passwords in arguments, pipes, or Launcher logs.
        subprocess.run(command, check=True)
        metadata = json.loads(result.read_text(encoding="utf-8"))
        async with await phone(udid) as lockdown:
            bundle_id, expiry = await install(lockdown, app, metadata)
    print(f"Installed {bundle_id}; signing expires {expiry.isoformat()}.")
    print("If asked, trust your developer in Settings > General > VPN & Device Management. Allow UI Automation and enter your passcode when iOS asks. Then press Enter to check WDA.")
    input()
    # Exercise the same startup path as Launcher, including DDI. No touch or text is sent.
    from .device import IOSDevice
    from .transport import USBTransport
    transport = await asyncio.to_thread(USBTransport, udid, bundle_id, device_lease=False)
    try:
        device = await asyncio.to_thread(IOSDevice, transport)
        info = await asyncio.to_thread(device.check_device)
        image = await asyncio.to_thread(device.screenshot_jpeg)
        if not image:
            raise ValueError("WDA started but did not return a screenshot")
        print(json.dumps({**info, "runner": bundle_id, "signing_expires_at": expiry.isoformat()}, indent=2))
    finally:
        await asyncio.to_thread(transport.close)
    print("WDA is ready. Return to Launcher, click Check, then Save and start.")
    return 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--udid")
    parser.add_argument("--state-dir", required=True, type=Path)
    parser.add_argument("--anisette-url", help="Optional HTTPS anisette v3 server")
    parser.add_argument("--pause", action="store_true", help="Keep a Launcher-opened console visible after completion")
    args = parser.parse_args(argv)
    try:
        with ExitStack() as stack:
            return asyncio.run(prepare(args, stack))
    except KeyboardInterrupt:
        print("Setup cancelled. The existing runner was not uninstalled.")
        return 1
    except Exception as exc:
        print(f"iPhone setup stopped: {exc}", file=sys.stderr)
        return 1
    finally:
        if args.pause:
            input("Press Enter to close this setup window.")


if __name__ == "__main__":
    raise SystemExit(main())
