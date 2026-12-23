"""Exclusive per-task access to the emulators validated for one CI job."""

from __future__ import annotations

import hashlib
import io
import os
import subprocess
import threading
import time
from contextlib import contextmanager, nullcontext
from pathlib import Path
from typing import BinaryIO, Callable, Iterator, Mapping

from PIL import Image

from adbandroid.bridge.adb import (
    ADBAndroidDevice,
    ADBCommandError,
    DEFAULT_UNICODE_INPUT_METHOD,
    NO_UNICODE_INPUT_METHOD,
)
from adbandroid.bridge.server import ADBBridgeServer
from runner.android_phone_bridge import (
    ANDROID_BRIDGE_PACKAGE, BridgeStartupError, _adb, emulator_board_network,
    ensure_emulator_ethernet, restart_ethernet_framework,
)
from runner.environment import mobilegym_bridge_bind_host


def android_serials(environment: Mapping[str, str]) -> list[str]:
    serials = (item.strip() for item in environment.get("ANDROID_SERIAL", "").split(","))
    return list(dict.fromkeys(serial for serial in serials if serial))


class UnhealthyDevice(RuntimeError):
    """An emulator failed the UI check while exclusively leased."""


def _check_display(device: ADBAndroidDevice, *, full: bool = False) -> None:
    # A retained emulator can be asleep or still drawing its first frame.
    # Only probe Home outside a task, never on a prepared fixture.
    for attempt in range(5 if full else 3):
        if attempt:
            time.sleep(2 if full else 1)
        try:
            device.check_device()
            device.keyevent("KEYCODE_WAKEUP")
            device.keyevent("KEYCODE_HOME")
            if full:
                device.keyevent("KEYCODE_BACK")
                device.dump_window_xml()
            jpeg, _, _ = device.screenshot_jpeg()
            with Image.open(io.BytesIO(jpeg)) as image:
                if image.getbbox() is not None:
                    return
            reason = "black Home screenshot"
        except (ADBCommandError, OSError) as exc:
            reason = str(exc)
    raise UnhealthyDevice(f"{device.serial} failed UI check: {reason}")


def check_black_result(serial: str, artifact_dir: Path) -> None:
    # A task can legitimately end on black. Confirm against the launcher
    # before returning the device to another worker.
    post = artifact_dir / "post.jpg"
    if post.is_file():
        with Image.open(post) as image:
            if image.getbbox() is None:
                _check_display(ADBAndroidDevice(serial), full=True)


class AndroidPool:
    def __init__(self, directory: Path, serials: list[str]):
        self.directory = directory
        self.serials = serials
        self._waiter = threading.Lock()
        self._next_claim = 0.0

    def _acquire(self, phone_bridge: bool) -> tuple[str, BinaryIO]:
        import fcntl

        # One waiter per suite polls independently. A Bridge waiter must
        # never block native tasks from using a native-only device.
        while True:
            busy = False
            for serial in self.serials:
                path = self.directory / hashlib.sha256(serial.encode()).hexdigest()
                handle = path.open("a+b")
                try:
                    fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    busy = True
                    handle.close()
                    continue
                if os.fstat(handle.fileno()).st_size or (
                    phone_bridge and path.with_suffix(".bridge-failed").exists()
                ):
                    handle.close()
                    continue
                return serial, handle
            if not busy:
                raise RuntimeError("All eligible Android devices are quarantined")
            time.sleep(0.1)

    @contextmanager
    def lease(self, owner: str, *, phone_bridge: bool = False) -> Iterator[str]:
        # Suite processes finish loading at slightly different times. Stagger
        # bursts within a suite so the first process cannot claim the whole
        # pool in milliseconds.
        with self._waiter:
            delay = self._next_claim - time.monotonic()
            if delay > 0:
                time.sleep(delay)
            serial, handle = self._acquire(phone_bridge)
            self._next_claim = time.monotonic() + 0.5
        with handle:
            # Only a clean exit clears this marker. SIGKILL must not expose a
            # stale reverse port, fixture or live daemon to a sibling suite.
            handle.write(owner.encode())
            handle.flush()
            try:
                yield serial
            except BridgeStartupError:
                # The route, network and Agent were removed successfully.
                # Native tasks can still use this device. Any cleanup error
                # replaces BridgeStartupError and leaves the full marker set.
                Path(handle.name).with_suffix(".bridge-failed").touch()
                handle.truncate(0)
                raise
            handle.truncate(0)


def prepare_bridge_device(
    serial: str, restart_slots: threading.Semaphore, emit: Callable[[str], None],
) -> None:
    """Called under an exclusive lease. Slow UI checks need no restart slot."""
    device = ADBAndroidDevice(serial)
    try:
        with restart_slots:
            restarted = ensure_emulator_ethernet(serial)
    except (RuntimeError, OSError, subprocess.TimeoutExpired) as exc:
        # Keep a working native device when only Ethernet failed.
        _check_display(device, full=True)
        raise BridgeStartupError(f"Ethernet setup failed: {exc}") from exc
    try:
        _check_display(device, full=True)
    except UnhealthyDevice as exc:
        if not restarted:
            raise
        # A framework boot can leave SystemUI stuck. Retry once, before
        # fixtures or an Agent exist, without repeating the bind mount.
        emit(f"RETRY   {serial} framework restart after {exc}")
        with restart_slots:
            restart_ethernet_framework(serial)
        _check_display(device, full=True)
    emit(f"READY   {serial} Ethernet and UI (framework restarted={restarted})")


@contextmanager
def task_environment(serial: str, phone_bridge: bool) -> Iterator[str]:
    device = ADBAndroidDevice(
        serial,
        unicode_input_method=NO_UNICODE_INPUT_METHOD if phone_bridge else DEFAULT_UNICODE_INPUT_METHOD,
    )
    _check_display(device)
    if not phone_bridge:
        packages = _adb(serial, "shell", "pm", "list", "packages", ANDROID_BRIDGE_PACKAGE)
        if f"package:{ANDROID_BRIDGE_PACKAGE}" in packages.splitlines():
            _adb(serial, "shell", "am", "force-stop", ANDROID_BRIDGE_PACKAGE)
    with emulator_board_network(serial, ethernet_prepared=True) if phone_bridge else nullcontext():
        server = ADBBridgeServer(device, host=mobilegym_bridge_bind_host())
        try:
            yield server.start(wait_for_handlers=True)
        finally:
            server.stop()
