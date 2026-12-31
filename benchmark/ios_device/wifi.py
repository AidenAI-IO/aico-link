"""Device-initiated iOS 27 pairing and developer services over Wi-Fi."""
from __future__ import annotations

import asyncio
import json
import sys
import uuid
from contextlib import asynccontextmanager


async def pair():
    from pymobiledevice3.remote.tunnel_service import PairableHostInfo, serve_pairable_host

    print("On the unlocked iPhone, open Settings > Privacy & Security > Developer Mode and tap Pair with Aico Link.", flush=True)
    result = await serve_pairable_host(
        PairableHostInfo(name="Aico Link"),
        pin_callback=lambda pin: print(f"Enter this code on the iPhone: {pin}", flush=True),
        timeout=300,
    )
    print("Paired. Device ID:", result.peer_device.udid, flush=True)


@asynccontextmanager
async def developer_tunnel(udid):
    if sys.platform == "darwin":
        from pymobiledevice3.remote.native_tunnel import NativeRemotedTunnel

        async with NativeRemotedTunnel(serial=udid) as rsd:
            if rsd.udid != udid:
                raise ValueError("Unexpected iPhone on the native developer tunnel.")
            yield rsd
        return

    from pymobiledevice3.remote.common import TunnelProtocol
    from pymobiledevice3.remote.remote_service_discovery import RemoteServiceDiscoveryService
    from pymobiledevice3.remote.tunnel_service import get_remote_pairing_tunnel_services, start_tunnel

    services = await get_remote_pairing_tunnel_services(udid=udid, bonjour_timeout=8)
    if not services:
        raise ValueError("Paired iPhone not found. Check Wi-Fi, Bonjour, and the pairing on this host.")
    # Discovery may connect to multiple addresses for the same phone.
    await asyncio.gather(*(s.close() for s in services[1:]), return_exceptions=True)
    async with start_tunnel(services[0], protocol=TunnelProtocol.TCP) as tunnel:
        async with RemoteServiceDiscoveryService((tunnel.address, tunnel.port)) as rsd:
            if rsd.udid != udid:
                raise ValueError("Unexpected iPhone on the wireless developer tunnel.")
            yield rsd


class WirelessClient:
    """Serialized loopback WDA requests via the paired runner's private container."""

    def __init__(self, afc, directory, missing_error=FileNotFoundError):
        self.missing_error = missing_error
        self.afc = afc
        self.directory = directory
        self.lock = asyncio.Lock()
        self.usable = True

    async def _request_json(self, method, path, payload=None):
        command = {"method": method, "path": path}
        if payload is not None:
            command["body"] = payload
        data = json.dumps(command).encode()
        async with self.lock:
            if not self.usable:
                raise RuntimeError("Wireless channel lost. Restart the bridge.")
            # Poison this channel on any failed/cancelled transfer. A late reply
            # must never be returned as the response to a different command.
            self.usable = False
            prefix = self.directory + "/"
            await self.afc.set_file_contents(prefix + "pending", data)
            await self.afc.rename(prefix + "pending", prefix + "request")
            response = prefix + "response"
            # The runner publishes the reply atomically. Reuse the first
            # stat for its length to avoid repeated AFC lookups over Wi-Fi.
            while True:
                try:
                    info = await self.afc.stat(response)
                    break
                except self.missing_error:
                    await asyncio.sleep(0.05)
            if info["st_ifmt"] != "S_IFREG" or not 0 < int(info["st_size"]) <= 32 << 20:
                raise RuntimeError("Invalid runner response file.")
            handle = await self.afc.fopen(response)
            try:
                raw = await self.afc.fread(handle, int(info["st_size"]))
            finally:
                await self.afc.fclose(handle)
            await self.afc.rm_single(response)
            reply = json.loads(raw)
            if not isinstance(reply, dict) or "value" not in reply:
                raise RuntimeError("Runner could not reach its local WDA service.")
            self.usable = True
            return reply


async def _watch_automation(control, pid):
    # Only retain a recognized startup failure, never raw app log messages.
    async for event in control:
        if event.pid == pid and "Timed out while enabling automation mode" in str(event.message):
            raise RuntimeError("XCTest timed out enabling UI Automation. Unlock the iPhone, enable Settings > Developer > Enable UI Automation and confirm the prompt on the phone.")


async def wait_for_channel(control, pid, afc, directory):
    watch = asyncio.create_task(_watch_automation(control, pid))
    try:
        deadline = asyncio.get_running_loop().time() + 90
        while not await afc.exists(directory):
            if watch.done():
                await watch
            if asyncio.get_running_loop().time() > deadline:
                raise RuntimeError("Install the --wireless-runner build and allow UI Automation on the iPhone.")
            await asyncio.sleep(0.4)
    finally:
        watch.cancel()
        await asyncio.gather(watch, return_exceptions=True)


@asynccontextmanager
async def wireless_runner(rsd, bundle):
    from pymobiledevice3.exceptions import AfcFileNotFoundError
    from pymobiledevice3.services.dvt.instruments.dvt_provider import DvtProvider
    from pymobiledevice3.services.dvt.instruments.process_control import ProcessControl
    from pymobiledevice3.services.house_arrest import HouseArrestService

    channel = str(uuid.uuid4())
    env = {"USE_IP": "127.0.0.1", "USE_PORT": "8100", "AICO_WDA_CHANNEL": channel,
           "WDA_PRODUCT_BUNDLE_IDENTIFIER": bundle}
    directory = "tmp/" + channel
    async with DvtProvider(rsd) as dvt, ProcessControl(dvt) as control:
        async with await HouseArrestService.create(rsd, bundle) as afc:
            pid = await control.launch(bundle, environment=env, extra_options={"ActivateSuspended": True})
            try:
                await wait_for_channel(control, pid, afc, directory)
                yield WirelessClient(afc, directory, AfcFileNotFoundError)
            finally:
                try:
                    if await control.process_identifier_for_bundle_identifier(bundle) == pid:
                        await control.kill(pid)
                finally:
                    if await afc.exists(directory):
                        await afc.rm(directory)
