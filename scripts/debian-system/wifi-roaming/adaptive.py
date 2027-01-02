#!/usr/bin/env python3
"""Measure post-association gateway delivery on the D80 development board."""

import argparse
import ipaddress
import os
from pathlib import Path
import re
import select
import signal
import socket
import subprocess
import tempfile
import time
from dataclasses import dataclass

NET = Path("/sys/class/net/wlan0")
CONTROL = "/run/wpa_supplicant/wlan0"
SENT = 25
INTERVAL = 0.25
WINDOW = 300  # Also bounds the one-use hint in the experimental supplicant.


@dataclass(frozen=True)
class Delivery:
    first: float
    gap: float
    missing: int

    @property
    def poor(self):
        return self.gap >= 1.0 or self.missing >= 6

    @property
    def good(self):
        return self.gap <= 0.6 and self.missing <= 1


def delivery(arrivals, elapsed):
    """Include both edges of the measurement and ignore duplicate replies."""
    seen = set()
    times = [0.0]
    for seq, delay in arrivals:
        if 1 <= seq <= SENT and seq not in seen:
            seen.add(seq)
            times.append(delay)
    # Require some evidence the gateway responds. Ignore the grace period
    # iputils waits after the final send if even one earlier reply is lost.
    end = (SENT - 1) * INTERVAL
    if len(seen) < 4 or not end <= elapsed <= 7.5:
        return None
    times.append(max(end, times[-1]))
    return Delivery(times[1], max(b - a for a, b in zip(times, times[1:])),
                    SENT - len(seen))


@dataclass
class Trial:
    started: float
    level: int
    width: int
    narrow: int = 0


class Policy:
    def __init__(self):
        self.trials = {}
        self.last_visit = None

    def observe(self, key, level, width, limited, result, now):
        """Compare similar visits. Every True authorizes one future request."""
        self.trials = {k: v for k, v in self.trials.items()
                       if 0 <= now - v.started < WINDOW}
        trial = self.trials.pop(key, None)
        if not result:
            return False
        if trial and abs(level - trial.level) > 5:
            trial = None

        if limited:
            # An ignored restriction is not a successful 20 MHz trial.
            if (not trial or not trial.narrow or width != 20 or
                    not result.good or trial.narrow >= 3):
                return False
            trial.narrow += 1
        elif width in (40, 80) and result.poor:
            if not trial or trial.width != width or trial.narrow:
                self.trials[key] = Trial(now, level, width)
                return False
            trial.narrow = 1
        else:
            return False

        self.trials[key] = trial
        return True


def gateway():
    routes = subprocess.check_output(
        ["ip", "-4", "route", "show", "default", "dev", "wlan0"],
        text=True, timeout=1)
    paths = routes.splitlines()
    if len(paths) != 1 or not paths[0].startswith("default via "):
        raise ValueError("no unique IPv4 gateway on wlan0")
    addr = ipaddress.IPv4Address(paths[0].split()[2])
    if addr.is_multicast or addr.is_unspecified or addr.is_loopback:
        raise ValueError("invalid gateway")
    return str(addr)


def replies(ping, events):
    """Stop probing on a link change. Leave the event for the main loop."""
    streams = [ping.stdout] if events is None else [ping.stdout, events]
    try:
        while True:
            ready, _, _ = select.select(streams, [], [], 8)
            if not ready:
                raise ValueError("gateway measurement timed out")
            if events in ready:
                event = events.recv(4096, socket.MSG_PEEK).partition(b">")[2]
                if event.startswith((b"CTRL-EVENT-CONNECTED ", b"CTRL-EVENT-DISCONNECTED ",
                                     b"CTRL-EVENT-TERMINATING")):
                    raise ValueError("connection changed")
                events.recv(4096)
            if ping.stdout in ready:
                line = ping.stdout.readline()
                if not line:
                    return
                yield line.decode(errors="replace")
    except BaseException:
        ping.terminate()
        raise


def measure(addr, events=None):
    # iputils flushes each reply. Use local monotonic time even if the board
    # synchronizes its wall clock while associating.
    arrivals = []
    sent = 0
    start = time.monotonic()
    with subprocess.Popen(
            ["ping", "-n", "-I", "wlan0", "-i", str(INTERVAL), "-c", str(SENT),
             "-w", "7", addr], stdout=subprocess.PIPE, bufsize=0,
            env={**os.environ, "LC_ALL": "C"}) as ping:
        for line in replies(ping, events):
            match = re.match(r"\d+ bytes from (\S+): icmp_seq=(\d+)", line)
            if match and match[1] == addr:
                arrivals.append((int(match[2]), time.monotonic() - start))
            if " packets transmitted," in line:
                sent = int(line.split()[0])
    # With both -w and -c, iputils may keep sending until it gets
    # SENT replies. Only the first SENT sequence numbers are comparable.
    if ping.returncode not in (0, 1) or sent < SENT:
        raise ValueError("gateway measurement failed")
    return delivery(arrivals, time.monotonic() - start)


def request(sock, cmd):
    sock.send(cmd.encode())
    return sock.recv(4096).decode(errors="replace").strip()


def link(sock):
    status = request(sock, "SIGNAL_POLL")
    info = dict(line.split("=", 1) for line in status.splitlines() if "=" in line)
    level, freq = int(info["RSSI"]), int(info["FREQUENCY"])
    if not -110 <= level < 0 or not 5000 <= freq < 5895:
        raise ValueError("no valid 5 GHz signal")
    width = {"20 MHz": 20, "40 MHz": 40, "80 MHz": 80}[info["WIDTH"]]
    return freq, width, level, (NET / "carrier_changes").read_text()


def sample(sock, policy=None, events=None):
    token = request(sock, "WIDTH_HINT") if policy else None
    if token == "FAIL":
        return
    freq, width, level, carrier = link(sock)
    if policy:
        serial, profile, bss, channel, target, limited = map(int, token.split())
        if serial == policy.last_visit:
            return
        policy.last_visit = serial
        if channel != freq or abs(target - level) > 5:
            return
    addr = gateway()
    result = measure(addr, events)
    after_freq, after_width, after_level, after_carrier = link(sock)
    if (freq, width, carrier, addr) != (after_freq, after_width, after_carrier, gateway()):
        raise ValueError("link or route changed")
    if policy:
        if request(sock, "WIDTH_HINT CHECK") != token or abs(target - after_level) > 5:
            return
        key = (profile, bss, freq, addr)
        narrow = policy.observe(key, target, width, limited, result, time.monotonic())
        if narrow and request(sock, "WIDTH_HINT " + token) != "OK":
            policy.trials.pop(key, None)
            raise ValueError("recommendation expired")
        print(f"visit={serial} bss={bss} target={target} next={'20' if narrow else 'normal'}",
              flush=True)
    metrics = (f"first={result.first:.3f}s gap={result.gap:.3f}s "
               f"missing={result.missing}/{SENT}" if result else "inconclusive")
    print(f"width={width} signal={level} {metrics}", flush=True)


def monitor(sock, events):
    if request(sock, "WIDTH_HINT CLEAR") != "OK":
        raise ValueError("requires the experimental supplicant")
    if request(events, "ATTACH") != "OK":
        raise ValueError("cannot subscribe to association events")
    policy = Policy()
    events.settimeout(None)
    try:
        while True:
            event = events.recv(4096).partition(b">")[2]
            if event.startswith(b"CTRL-EVENT-TERMINATING"):
                break
            if not event.startswith(b"CTRL-EVENT-CONNECTED "):
                continue
            try:
                sample(sock, policy, events)
            except (KeyError, ValueError, subprocess.SubprocessError) as exc:
                print(f"Skipped measurement: {exc}", flush=True)
    finally:
        try:
            request(sock, "WIDTH_HINT CLEAR")
            events.send(b"DETACH")
        except OSError:
            pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--auto", action="store_true",
                        help="observe future connections and recommend width")
    args = parser.parse_args()
    if (int((NET / "device/vendor").read_text(), 0),
            int((NET / "device/device").read_text(), 0)) != (0xc8a1, 0x0082):
        raise ValueError("expected D80 SDIO on wlan0")
    with tempfile.TemporaryDirectory() as tmp, \
            socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as sock, \
            socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as events:
        for client, name in ((sock, "ctrl"), (events, "events")):
            client.bind(os.path.join(tmp, name))
            client.connect(CONTROL)
            client.settimeout(2)
        if args.auto:
            signal.signal(signal.SIGTERM, signal.default_int_handler)
            monitor(sock, events)
        else:
            sample(sock)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
    except (KeyError, ValueError, OSError, subprocess.SubprocessError) as error:
        raise SystemExit(f"Cannot measure Wi-Fi delivery: {error}") from error
