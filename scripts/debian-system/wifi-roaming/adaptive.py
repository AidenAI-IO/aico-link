#!/usr/bin/env python3
"""Measure post-association packet delivery on the D80 development board."""

import argparse
import ipaddress
import os
from pathlib import Path
import re
import select
import signal
import socket
import struct
import subprocess
import tempfile
import time
from collections import deque
from contextlib import contextmanager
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
    # Require some evidence of delivery. Ignore the grace period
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


def readable(stream, events, timeout):
    """Leave a link change queued for the monitor and abort this sample."""
    streams = [stream] if events is None else [stream, events]
    ready, _, _ = select.select(streams, [], [], timeout)
    if events in ready:
        event = events.recv(4096, socket.MSG_PEEK).partition(b">")[2]
        if event.startswith((b"CTRL-EVENT-CONNECTED ", b"CTRL-EVENT-DISCONNECTED ",
                             b"CTRL-EVENT-TERMINATING")):
            raise ValueError("connection changed")
        events.recv(4096)
    return stream in ready


def replies(ping, events):
    try:
        deadline = time.monotonic() + 8
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise ValueError("gateway measurement timed out")
            if readable(ping.stdout, events, remaining):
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


# A controlled LAN peer can distinguish uplink trouble from a downlink gap.
# Only the initial uplink starts the peer's clock. Subsequent sends in both
# directions follow that endpoint's own schedule, independent of replies.
PORT = 42147
PACKET = struct.Struct("!4s8sB")
REPORT = struct.Struct(f"!{SENT}H")
ABSENT = 65535
REPORT_WAIT = 16  # Extra seconds for a report during a long downlink stall.


@contextmanager
def endpoint(address, board):
    ip = ipaddress.IPv4Address(address)
    if ip.is_multicast or ip.is_unspecified or ip.is_loopback or ip.is_reserved:
        raise ValueError("expected a unicast LAN peer")
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        sock.setsockopt(socket.IPPROTO_IP, socket.IP_TTL, 1)
        if board:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"wlan0\0")
        sock.bind(("", PORT))
        # Restrict incoming datagrams and outgoing probes to the configured peer.
        sock.connect((str(ip), PORT))
        if sock.getsockname()[0] == str(ip):
            raise ValueError("peer must be a different host")
        yield sock


def slots(sock, events, count, interval=INTERVAL):
    """Yield send slots or received packets. Reject local scheduling stalls."""
    start = time.monotonic()
    seq = 1
    while True:
        elapsed = time.monotonic() - start
        due = (seq - 1) * interval
        if elapsed - due > INTERVAL / 2:
            raise ValueError("probe scheduler fell behind")
        if elapsed >= due:
            if seq > count:
                return
            yield seq, elapsed, None
            seq += 1
        elif readable(sock, events, due - elapsed):
            elapsed = time.monotonic() - start
            if elapsed < due:
                yield 0, elapsed, sock.recv(PACKET.size + REPORT.size + 1)


def serve_visit(sock, tag, first, recent):
    """Return a superseding probe or the latest completed uplink report."""
    report = None
    received = [ABSENT] * SENT
    received[first - 1] = 0
    # Send the uplink arrival times twice, after all scheduled probes.
    for seq, elapsed, data in slots(sock, None, SENT + 2):
        if seq:
            if seq <= SENT:
                sock.send(PACKET.pack(b"DOWN", tag, seq))
            else:
                report = PACKET.pack(b"DONE", tag, 0) + REPORT.pack(*received)
                sock.send(report)
        elif len(data) == PACKET.size:
            kind, visit, num = PACKET.unpack(data)
            if kind != b"UP01" or not 1 <= num <= SENT:
                continue
            if visit not in recent:
                # A new connection cancelled the board's previous measurement.
                return data, None
            if visit == tag and received[num - 1] == ABSENT:
                received[num - 1] = round(elapsed * 1000)
    return None, report


def serve(address):
    with endpoint(address, board=False) as sock:
        print("Waiting for board probes", flush=True)
        recent = deque(maxlen=8)
        report = None
        while True:
            try:
                data = sock.recv(PACKET.size + 1)
                while data and len(data) == PACKET.size:
                    kind, tag, first = PACKET.unpack(data)
                    if kind == b"MORE" and report and tag == recent[-1]:
                        sock.send(report)
                        break
                    if kind != b"UP01" or not 1 <= first <= SENT or tag in recent:
                        break
                    recent.append(tag)
                    report = None
                    data, report = serve_visit(sock, tag, first, recent)
            except (ConnectionRefusedError, ValueError) as exc:
                print(f"Skipped peer visit: {exc}", flush=True)


def uplink_delivery(report):
    """Measure interarrival times entirely on the peer clock."""
    if report is None:
        return None
    up = sorted(((n, ms / 1000) for n, ms in enumerate(report, 1) if ms != ABSENT),
                key=lambda item: item[1])
    # The peer's first reception defines its time zero. A short span may
    # indicate that the entire start of the uplink was queued.
    if not up or up[0][1] != 0 or up[-1][1] > 7:
        return None
    return delivery(up, 7)


def read_report(data, tag):
    if (len(data) == PACKET.size + REPORT.size and
            PACKET.unpack_from(data) == (b"DONE", tag, 0)):
        return REPORT.unpack_from(data, PACKET.size)
    return None


def measure_peer(address, events):
    tag = os.urandom(8)
    down, report = [], None
    with endpoint(address, board=True) as sock:
        for seq, elapsed, data in slots(sock, events, SENT + 3):
            if seq:
                if seq <= SENT:
                    sock.send(PACKET.pack(b"UP01", tag, seq))
            elif len(data) == PACKET.size:
                kind, visit, num = PACKET.unpack(data)
                if kind == b"DOWN" and visit == tag and 1 <= num <= SENT:
                    down.append((num, elapsed))
            else:
                report = read_report(data, tag) or report

        # A long stall can swallow both reports. Freeze the downlink window
        # before asking again. Require a timely start to rule out a late peer.
        result = delivery(down, 7)
        if not report and result and result.poor and result.first <= 0.6:
            for seq, _, data in slots(sock, events, REPORT_WAIT, interval=1):
                if seq:
                    sock.send(PACKET.pack(b"MORE", tag, 0))
                else:
                    report = read_report(data, tag)
                    if report:
                        break
    return uplink_delivery(report), result


def metrics(result, first=True):
    if not result:
        return "inconclusive"
    prefix = f"first={result.first:.3f}s " if first else ""
    return f"{prefix}gap={result.gap:.3f}s missing={result.missing}/{SENT}"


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


def sample(sock, policy=None, events=None, peer=None):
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
    if peer:
        try:
            up, down = measure_peer(peer, events)
        except OSError as exc:
            raise ValueError("LAN peer measurement failed") from exc
        # A round trip alone cannot show which direction stalled.
        result = down if up and up.good else None
        summary = f"up[{metrics(up, first=False)}] down[{metrics(down)}]"
        if result is None:
            summary += " skipped"
    else:
        result = measure(addr, events)
        summary = metrics(result)
    after_freq, after_width, after_level, after_carrier = link(sock)
    if (freq, width, carrier, addr) != (after_freq, after_width, after_carrier, gateway()):
        raise ValueError("link or route changed")
    if policy:
        if request(sock, "WIDTH_HINT CHECK") != token or abs(target - after_level) > 5:
            return
        key = (profile, bss, freq, addr, peer)
        narrow = policy.observe(key, target, width, limited, result, time.monotonic())
        if narrow and request(sock, "WIDTH_HINT " + token) != "OK":
            policy.trials.pop(key, None)
            raise ValueError("recommendation expired")
        print(f"visit={serial} bss={bss} target={target} next={'20' if narrow else 'normal'}",
              flush=True)
    print(f"width={width} signal={level} {summary}", flush=True)


def monitor(sock, events, peer=None):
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
                sample(sock, policy, events, peer)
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
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--peer", metavar="LAN_IP",
                      help="measure both directions against a LAN peer instead of ping")
    mode.add_argument("--serve", metavar="BOARD_IP",
                      help="run on a LAN peer for one specified board")
    args = parser.parse_args()
    if args.serve is not None:
        if args.auto:
            parser.error("--auto is a board option")
        serve(args.serve)
        return
    if args.peer is not None:
        args.peer = str(ipaddress.IPv4Address(args.peer))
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
            monitor(sock, events, args.peer)
        else:
            sample(sock, peer=args.peer)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
    except (KeyError, ValueError, OSError, subprocess.SubprocessError) as error:
        raise SystemExit(f"Cannot measure Wi-Fi delivery: {error}") from error
