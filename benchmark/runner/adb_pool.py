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
from runner.android_phone_bridge import ANDROID_BRIDGE_PACKAGE, _adb, emulator_board_network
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

    def _acquire(self) -> tuple[str, BinaryIO]:
        import fcntl

        # One waiter per suite competes for the next free device. Only the
        # holder of the queue lock polls, even with many idle suite workers.
        with (self.directory / "queue").open("ab") as queue:
            fcntl.flock(queue, fcntl.LOCK_EX)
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
                    if os.fstat(handle.fileno()).st_size:
                        # An interrupted owner dropped its lock without cleanup.
                        handle.close()
                        continue
                    return serial, handle
                if not busy:
                    raise RuntimeError("All Android devices quarantined after interrupted setup or cleanup")
                time.sleep(0.1)

    @contextmanager
    def lease(self, owner: str) -> Iterator[str]:
        # Suite processes finish loading at slightly different times. Stagger
        # bursts within a suite so the first process cannot claim the whole
        # pool in milliseconds. Never sleep while holding the shared queue.
        with self._waiter:
            delay = self._next_claim - time.monotonic()
            if delay > 0:
                time.sleep(delay)
            serial, handle = self._acquire()
            self._next_claim = time.monotonic() + 0.5
        with handle:
            # Only a clean exit clears this marker. SIGKILL must not expose a
            # stale reverse port, fixture or live daemon to a sibling suite.
            handle.write(owner.encode())
            handle.flush()
            yield serial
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
        # The framework can restart during board setup. Wake the display
        # before the companion app tries to establish its connection.
        if phone_bridge:
            device.keyevent("KEYCODE_WAKEUP")
        server = ADBBridgeServer(device, host=mobilegym_bridge_bind_host())
        try:
            yield server.start(wait_for_handlers=True)
        finally:
            server.stop()
