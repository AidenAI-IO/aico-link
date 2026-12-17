"""Check whether the MobileGym simulator models velocity-dependent fling.

On a real phone the swipe duration changes the fling distance: a slow drag barely
coasts while a fast flick flies past. This script holds the finger travel fixed
and sweeps the duration, which isolates whether the simulator's inertia responds
to velocity at all.

    python scripts/measure_scroll_velocity.py --phone-api-url http://127.0.0.1:9090
"""

from __future__ import annotations

import argparse
import asyncio
import sys
from pathlib import Path

BENCHMARK_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(BENCHMARK_ROOT))

from mobilegym.bridge.actions import Action, ActionType
from mobilegym.bridge.remote import remote_phones
from mobilegym.standalone import phone_service

DURATIONS_MS = [120, 300, 600, 1200, 2400]
FINGER_START_Y = 800
FINGER_END_Y = 400  # fixed 400 normalized units of travel in every trial


async def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--phone-api-url", default="")
    args = parser.parse_args()
    with phone_service(args.phone_api_url, 1) as (url, key):
        async with remote_phones(url, key, 1) as (env,):
            await measure(env)
    return 0


async def measure(env):
    print(f"fixed finger travel: y {FINGER_START_Y} -> {FINGER_END_Y} (400 normalized units)\n")
    print(f"{'duration_ms':>12} | {'scrollTop after':>16} | {'scroll delta':>12}")
    print("-" * 46)
    for duration in DURATIONS_MS:
        await env.reset(["scroll_lab"])
        await env.foreground_app("scroll_lab")
        before = await env.scroll_top()
        action = Action(
            ActionType.SWIPE,
            {
                "point1": [500, FINGER_START_Y],
                "point2": [500, FINGER_END_Y],
                "duration": duration,
            },
        )
        await env.step(action)
        await asyncio.sleep(1.2)
        after = await env.scroll_top()
        delta = None if (before is None or after is None) else after - before
        print(f"{duration:>12} | {str(after):>16} | {str(delta):>12}")


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))
