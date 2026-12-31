from __future__ import annotations

import argparse
import asyncio
import json
import signal
import sys
import threading
from pathlib import Path

from .device import IOSDevice
from .permissions import PermissionPolicy
from .server import IOSServer, link_handler
from .transport import USBTransport


def main(argv=None):
    parser = argparse.ArgumentParser(description="Connect a real iPhone to the local Agent through USB or Wi-Fi and WebDriverAgent")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--pair-wifi", action="store_true", help="Pair this Linux host with an iOS 27+ iPhone over Wi-Fi, then exit")
    mode.add_argument("--wifi", action="store_true", help="Run the installed WDA runner over the paired developer tunnel")
    parser.add_argument("--link-control", action="store_true", help="Serve only guarded iOS alert and input commands for Aico Link")
    parser.add_argument("--udid", help="Select an iPhone; required over Wi-Fi")
    parser.add_argument("--xctrunner", help="Start this installed, signed WDA test runner and stop it with the bridge")
    parser.add_argument("--port", type=int, default=8896)
    parser.add_argument("--task-id", default="ios-device")
    parser.add_argument("--permission-policy", type=Path, help="Explicit prompt/button signatures to handle automatically before screenshots")
    parser.add_argument("--probe", action="store_true", help="Check WDA without sending input or applying permission rules")
    parser.add_argument("--stop-file", type=Path, help="Launcher-owned request for cooperative shutdown")
    args = parser.parse_args(argv)
    if not 0 <= args.port <= 65535 or not args.task_id.strip():
        parser.error("port must be in [0, 65535] and task-id must not be empty")
    if args.link_control and (args.permission_policy or args.task_id != "ios-device" or args.pair_wifi):
        parser.error("--link-control cannot use --permission-policy, a custom --task-id or --pair-wifi")
    if args.pair_wifi:
        from .wifi import pair
        try:
            asyncio.run(pair())
            return 0
        except (Exception, KeyboardInterrupt) as exc:
            print(f"Wi-Fi pairing stopped: {exc or type(exc).__name__}", file=sys.stderr)
            return 1
    if args.wifi and (not args.udid or not args.xctrunner):
        parser.error("--wifi requires --udid and --xctrunner")
    transport = None
    bridge = None
    stopped = threading.Event()
    previous_handlers = {signum: signal.signal(signum, lambda *_: stopped.set())
                         for signum in (signal.SIGINT, signal.SIGTERM)}

    def stop_requested():
        return stopped.is_set() or bool(args.stop_file and args.stop_file.exists())

    try:
        policy = PermissionPolicy.load(args.permission_policy) if args.permission_policy and not args.probe else PermissionPolicy()
        transport = USBTransport(args.udid, args.xctrunner, stop_requested=stop_requested, wifi=args.wifi)
        device = IOSDevice(transport, policy)
        info = device.check_device()
        if getattr(transport, "runner_bundle_id", None):
            info.update(runner=transport.runner_bundle_id, signing_expires_at=transport.signing_expires_at)
        if args.wifi and args.probe:
            image, width, height = device.screenshot_jpeg()
            info.update(screenshot_bytes=len(image), width=width, height=height)
        if args.probe:
            print(json.dumps(info, indent=2))
            return 0
        bridge = IOSServer(device, port=args.port, handler_factory=link_handler if args.link_control else None)
        if not args.link_control:
            if args.wifi:
                bridge.state.task_lease_ttl_sec = float("inf")
            bridge.state.acquire(args.task_id)
        endpoint = bridge.start()
        if args.link_control:
            print(json.dumps({"endpoint": endpoint, "link_control": True, **info}), flush=True)
        else:
            print(json.dumps({"endpoint": endpoint, "task_id": args.task_id, **info}), flush=True)
            print(f"Agent flags: --device-type iOS --environment-bridge-mode --environment-bridge-endpoint {endpoint} --benchmark-task-id {args.task_id}", flush=True)
        while not stopped.wait(0.2):
            if args.stop_file and args.stop_file.exists():
                break
        return 0
    except (OSError, ValueError, RuntimeError, ImportError) as exc:
        if stop_requested():
            return 0
        print(str(exc), file=sys.stderr)
        return 1
    finally:
        try:
            if bridge:
                bridge.stop()
            if transport:
                try:
                    transport.close()
                except RuntimeError as exc:
                    print(str(exc), file=sys.stderr)
                    if not stop_requested():
                        raise
        finally:
            for signum, handler in previous_handlers.items():
                signal.signal(signum, handler)


if __name__ == "__main__":
    raise SystemExit(main())
