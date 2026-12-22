"""Exclusive per-task access to the emulators validated for one CI job."""

from __future__ import annotations

import hashlib
import os
import threading
import time
from contextlib import contextmanager, nullcontext
from pathlib import Path
from typing import BinaryIO, Iterator, Mapping

from adbandroid.bridge.adb import (
    ADBAndroidDevice,
    DEFAULT_UNICODE_INPUT_METHOD,
    NO_UNICODE_INPUT_METHOD,
)
from adbandroid.bridge.server import ADBBridgeServer
from runner.android_phone_bridge import (
    ANDROID_BRIDGE_PACKAGE, BridgeStartupError, _adb, emulator_board_network,
)
from runner.environment import mobilegym_bridge_bind_host


def android_serials(environment: Mapping[str, str]) -> list[str]:
    serials = (item.strip() for item in environment.get("ANDROID_SERIAL", "").split(","))
    return list(dict.fromkeys(serial for serial in serials if serial))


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


@contextmanager
def task_environment(serial: str, phone_bridge: bool) -> Iterator[str]:
    device = ADBAndroidDevice(
        serial,
        unicode_input_method=NO_UNICODE_INPUT_METHOD if phone_bridge else DEFAULT_UNICODE_INPUT_METHOD,
    )
    device.check_device()
    if not phone_bridge:
        packages = _adb(serial, "shell", "pm", "list", "packages", ANDROID_BRIDGE_PACKAGE)
        if f"package:{ANDROID_BRIDGE_PACKAGE}" in packages.splitlines():
            _adb(serial, "shell", "am", "force-stop", ANDROID_BRIDGE_PACKAGE)
    with emulator_board_network(serial) if phone_bridge else nullcontext():
        server = ADBBridgeServer(device, host=mobilegym_bridge_bind_host())
        try:
            yield server.start(wait_for_handlers=True)
        finally:
            server.stop()
