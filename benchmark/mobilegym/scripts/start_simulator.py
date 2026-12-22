#!/usr/bin/env python3
"""Run the Aico Environment Bridge against the standalone MobileGym API.

The bridge leases phones from the service and exposes device operations to device-cli.
"""
from __future__ import annotations

import argparse
import asyncio
import logging
import os
import signal
import sys
from pathlib import Path
from typing import Any

import httpx

BENCHMARK_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(BENCHMARK_ROOT))
from mobilegym.bridge.remote import remote_phones

DEFAULT_BRIDGE_REQUEST_TIMEOUT_SEC = 180


class SimulatorError(RuntimeError):
    pass


async def run_simulator(args: argparse.Namespace) -> int:
    if args.parallel_envs < 1 or args.bridge_request_timeout_sec <= 0:
        raise SimulatorError("Phone count and request timeout must be positive")
    if args.phone_api_timing:
        logging.basicConfig()
        logging.getLogger("mobilegym.bridge.remote").setLevel(logging.DEBUG)

    # Release any acquired phones if stopped before the listener starts.
    def interrupt(*_):
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, interrupt)
    try:
        key = os.getenv("MOBILEGYM_API_KEY", "")
        async with remote_phones(
            args.phone_api_url, key, args.parallel_envs, retry_seconds=args.pool_retry_sec,
            allow_partial=args.allow_partial,
        ) as phones:
            keepers = [asyncio.create_task(p.keep_alive()) for p in phones]
            try:
                if args.lifetime_file:
                    args.lifetime_file.touch(mode=0o600, exist_ok=False)
                try:
                    return await serve_bridge(args, phones)
                finally:
                    if args.lifetime_file:
                        args.lifetime_file.unlink(missing_ok=True)
            finally:
                for task in keepers:
                    task.cancel()
                await asyncio.gather(*keepers, return_exceptions=True)
    except (ValueError, RuntimeError, httpx.HTTPError, OSError) as exc:
        raise SimulatorError(f"MobileGym startup or shutdown failed: {exc}") from exc


async def serve_bridge(args: argparse.Namespace, envs: list[Any]) -> int:
    from mobilegym.bridge.episode import BridgeEpisodeState, BridgeTaskRouter
    from mobilegym.bridge.server import BridgeServer

    print(f"Leased {len(envs)} MobileGym phone(s)", flush=True)

    # Create bridge
    owner_loop = asyncio.get_running_loop()
    bridge_states = [BridgeEpisodeState(env, owner_loop) for env in envs]
    bridge_state = bridge_states[0] if len(bridge_states) == 1 else BridgeTaskRouter(bridge_states)
    bridge = BridgeServer(
        bridge_state,
        mobilegym_commit=envs[0].commit,
        host=args.bridge_host,
        port=args.bridge_port,
        public_host=args.bridge_public_host or None,
        request_timeout_sec=args.bridge_request_timeout_sec,
        default_aico_app=args.default_aico_app,
    )

    bridge_url = bridge.start()
    print(f"✓ Bridge server started at {bridge_url}", flush=True)

    # Write bridge URL to file if requested
    if args.bridge_url_file:
        url_file = Path(args.bridge_url_file)
        url_file.parent.mkdir(parents=True, exist_ok=True)
        url_file.write_text(bridge_url)
        print(f"✓ Bridge URL written to {args.bridge_url_file}", flush=True)

    print("\n" + "=" * 60, flush=True)
    print("MobileGym bridge ready", flush=True)
    print("=" * 60, flush=True)
    print(f"Bridge URL: {bridge_url}", flush=True)
    print(f"Health check: curl {bridge_url}/health", flush=True)
    print("\nPress Ctrl+C to stop...", flush=True)
    print("=" * 60 + "\n", flush=True)

    # Setup signal handlers
    stop_event = asyncio.Event()

    def signal_handler(sig, frame):
        print("\n\nReceived shutdown signal, stopping...", flush=True)
        owner_loop.call_soon_threadsafe(stop_event.set)

    signal.signal(signal.SIGINT, signal_handler)
    signal.signal(signal.SIGTERM, signal_handler)

    # Wait for stop signal
    try:
        if args.parent_pid or args.lifetime_file:
            # Detached CLI bridges own a unique file so a saved stop command
            # cannot signal a reused PID or a later launch with the same name.
            while not stop_event.is_set():
                if args.parent_pid and os.getppid() != args.parent_pid:
                    break
                if args.lifetime_file and not args.lifetime_file.exists():
                    break
                try:
                    await asyncio.wait_for(stop_event.wait(), timeout=2)
                except asyncio.TimeoutError:
                    pass
        else:
            await stop_event.wait()
    finally:
        print("Shutting down bridge server...", flush=True)
        bridge.stop()
        print("✓ Bridge stopped", flush=True)
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Lease virtual phones from the MobileGym API and run the local Aico bridge.",
    )

    mobilegym = parser.add_argument_group("MobileGym phone service")
    mobilegym.add_argument(
        "--phone-api-url",
        default=os.getenv("MOBILEGYM_PHONE_API_URL", ""),
        help="Phone API root (defaults to MOBILEGYM_PHONE_API_URL). Requires MOBILEGYM_API_KEY.",
    )
    mobilegym.add_argument(
        "--phone-api-timing",
        action="store_true",
        help="Log client elapsed time and Server-Timing for remote phone requests",
    )
    mobilegym.add_argument(
        "--parallel-envs",
        type=int,
        default=int(os.getenv("MOBILEGYM_PARALLEL_ENVS", "1")),
        help="Number of MobileGym envs behind one bridge (default: 1)",
    )
    mobilegym.add_argument("--allow-partial", action="store_true")
    mobilegym.add_argument("--pool-retry-sec", type=int, help="Retry budget for phone allocation")
    bridge = parser.add_argument_group("Bridge server")
    bridge.add_argument("--parent-pid", type=int, help=argparse.SUPPRESS)
    bridge.add_argument("--lifetime-file", type=Path, help=argparse.SUPPRESS)
    bridge.add_argument(
        "--bridge-host",
        default=os.getenv("AICO_BRIDGE_BIND_HOST", "127.0.0.1"),
        help="Bridge server bind host (default: 127.0.0.1)",
    )
    bridge.add_argument(
        "--bridge-port",
        type=int,
        default=int(os.getenv("AICO_BRIDGE_PORT", "0")),
        help="Bridge server port (default: auto-assign)",
    )
    bridge.add_argument(
        "--bridge-public-host",
        default=os.getenv("AICO_BRIDGE_PUBLIC_HOST"),
        help="Bridge server public hostname (for Docker networking)",
    )
    bridge.add_argument(
        "--bridge-url-file",
        type=Path,
        help="Write bridge URL to this file",
    )
    bridge.add_argument(
        "--bridge-request-timeout-sec",
        type=float,
        default=DEFAULT_BRIDGE_REQUEST_TIMEOUT_SEC,
        help=f"Bridge request timeout in seconds (default: {DEFAULT_BRIDGE_REQUEST_TIMEOUT_SEC})",
    )
    bridge.add_argument(
        "--default-aico-app",
        action="store_true",
        help="Enable an active simulated Aico App in every episode unless task setup overrides it.",
    )

    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    try:
        return asyncio.run(run_simulator(args))
    except SimulatorError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        print("\nInterrupted", file=sys.stderr)
        return 130


if __name__ == "__main__":
    sys.exit(main())
