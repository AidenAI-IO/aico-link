#!/usr/bin/env python3
"""Behaviour tests for aico-wifi-roam-guard against a scripted supplicant."""

from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
PATH = Path(__file__).parents[1] / "overlay-debian/usr/lib/aico/aico-wifi-roam-guard"
loader = SourceFileLoader("roam_guard", str(PATH))
guard = module_from_spec(spec_from_loader(loader.name, loader))
loader.exec_module(guard)

CURRENT, OTHER = b"02:00:00:00:00:01", b"02:00:00:00:00:02"
STATUS = {b"wpa_state": b"COMPLETED", b"ssid": b"mesh", b"bssid": CURRENT,
          b"id": b"1", b"freq": b"5180", b"ip_address": b"192.0.2.2"}


class Supplicant:
    """Answer control commands and record the ones that change state."""

    def __init__(self, live, scanned, ages=None):
        self.live, self.scanned, self.ages = live, scanned, ages or {}
        self.signal_replies = iter(())
        self.status = STATUS
        self.update_config = b"1"
        self.globals = {b"passive_scan": b"0", b"scan_cur_freq": b"0", b"freq_list": b"FAIL"}
        self.actions = []

    def getpeername(self):
        return "wlan0"

    def settimeout(self, _):
        pass

    def send(self, command):
        verb = command.split()[0]
        if verb == b"STATUS":
            self.reply = b"\n".join(k + b"=" + v for k, v in self.status.items())
        elif command == b"GET update_config":
            self.reply = self.update_config
        elif verb == b"GET":
            self.reply = self.globals[command.split()[1]]
        elif verb == b"GET_NETWORK":
            self.reply = b"FAIL"
        elif verb == b"SIGNAL_POLL":
            self.reply = next(self.signal_replies, b"RSSI=%d" % self.live)
        elif verb == b"SCAN_RESULTS":
            self.reply = b"header\n" + b"\n".join(
                b"%s\t%s\t%d\t[ESS]\tmesh" % (ap, freq, level)
                for ap, (freq, level) in self.scanned.items())
        elif verb == b"BSS":
            self.reply = b"age=%d" % self.ages.get(command.split()[1], 0)
        else:
            self.actions.append(command)
            self.reply = b"OK"

    def recv(self, _):
        return self.reply


class CandidateTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.primary = root / "selected.conf"
        self.primary.write_text("update_config=1\n")
        runtime = root / "runtime.conf"
        policy = PATH.parents[3] / "etc/aico/wifi-roaming.conf"
        subprocess.run([PATH.with_name("aico-wifi-roaming"), self.primary, policy, runtime], check=True)
        self.enterContext(mock.patch.object(guard, "POLICY", runtime))
        self.trigger = self.enterContext(mock.patch.object(guard.subprocess, "run"))
        sock = self.enterContext(mock.patch.object(guard.socket, "socket"))
        self.events = sock.return_value.__enter__.return_value
        self.events.recv.side_effect = self.scan_events()

    @staticmethod
    def scan_events():
        while True:
            yield b"OK"  # ATTACH
            yield b"<3>CTRL-EVENT-SCAN-STARTED "
            yield b"<3>CTRL-EVENT-SCAN-RESULTS "
            yield b"OK"  # DETACH

    def test_live_signal_overrides_the_scan_entry_of_the_current_ap(self):
        ctrl = Supplicant(-90, {CURRENT: (b"5180", -74), OTHER: (b"2422", -72)})
        self.assertEqual(guard.evaluate(ctrl, STATUS, {b"2422", b"5180"}), "rescan")
        self.assertEqual(self.trigger.call_args.args[0][-3:], ["freq", b"2422", b"5180"])
        self.assertEqual(ctrl.actions, [b"SCAN bssid=" + OTHER + b" freq=2422"])

    def test_disconnect_before_or_during_survey_leaves_reconnect_to_supplicant(self):
        ctrl = Supplicant(-90, {OTHER: (b"2422", -60)})
        self.events.recv.side_effect = [b"OK", b"OK"] * 2  # attach and detach only
        ctrl.status = {b"wpa_state": b"DISCONNECTED"}
        self.assertIsNone(guard.evaluate(ctrl, STATUS, None))
        ctrl.status = STATUS
        state = Path(self.enterContext(tempfile.TemporaryDirectory())) / "state.json"
        self.enterContext(mock.patch.object(guard, "SUSPEND_STATE", state))
        state.write_text('{"wifi": true, "mcu": false}')
        self.assertIsNone(guard.evaluate(ctrl, STATUS, None))
        self.trigger.assert_not_called()

        # Power recovery can reconnect Wi-Fi while the MCU still needs cleanup.
        pending = '{"wifi": false, "mcu": true}'
        state.write_text(pending)
        self.events.recv.side_effect = [b"OK", b"<3>CTRL-EVENT-SCAN-STARTED",
                                        b"<3>CTRL-EVENT-DISCONNECTED reason=3 locally_generated=1",
                                        b"OK"]
        self.assertIsNone(guard.evaluate(ctrl, STATUS, None))
        self.trigger.assert_called_once()
        self.assertEqual(state.read_text(), pending)
        self.assertEqual(ctrl.actions, [])

    def test_marginal_or_stale_candidates_are_not_requested(self):
        for level, age in ((-74, 0), (-60, 5)):
            ctrl = Supplicant(-80, {OTHER: (b"2422", level)}, {OTHER: age})
            self.assertEqual(guard.evaluate(ctrl, STATUS, None), "hold")
            self.assertEqual(ctrl.actions, [])

    def test_reloaded_global_restrictions_block_external_surveys(self):
        ctrl = Supplicant(-90, {OTHER: (b"2422", -60)})
        for key, value in ((b"passive_scan", b"1"), (b"scan_cur_freq", b"1"),
                           (b"freq_list", b"2412")):
            with self.subTest(key=key), mock.patch.dict(ctrl.globals, {key: value}):
                self.events.recv.side_effect = self.scan_events()
                self.assertIsNone(guard.evaluate(ctrl, STATUS, None))
        # Debian 2.10 returns FAIL for GET freq_list even with a global limit.
        self.events.recv.side_effect = self.scan_events()
        self.primary.write_text("  freq_list=2412\n")
        self.assertIsNone(guard.evaluate(ctrl, STATUS, {b"5180"}))
        self.trigger.assert_not_called()
        self.assertEqual(ctrl.actions, [])
        self.events.recv.side_effect = self.scan_events()
        self.primary.write_text("# freq_list=2412\nnetwork={\n    freq_list=2412\n}\n")
        self.assertEqual(guard.evaluate(ctrl, STATUS, None), "rescan")

    @mock.patch.object(guard, "gateway", return_value=b"192.0.2.1")
    def test_return_is_confirmed_only_while_the_link_works(self, _gateway):
        for ping, arp, expected in ((0, 1, "confirm"), (1, 0, "confirm"),
                                    (1, 2, "confirm"), (1, 1, "rescan")):
            with self.subTest(ping=ping, arp=arp):
                ctrl = Supplicant(-82, {OTHER: (b"2422", -70)})
                health = guard.GatewayCheck()
                # First verify a gateway that filters ICMP but replies to ARP.
                results = {"ping": 1, "arping": 0, "iw": 0}
                self.trigger.side_effect = lambda cmd, **kw: subprocess.CompletedProcess(
                    cmd, results[cmd[0]])
                health.check(ctrl, STATUS, ctrl.live)
                results.update(ping=ping, arping=arp)
                self.assertEqual(guard.evaluate(ctrl, STATUS, None, OTHER, health.responds), expected)
                self.assertEqual(len(ctrl.actions), expected == "rescan")


class GatewayTest(unittest.TestCase):
    def setUp(self):
        for name in ("gateway", "reachable"):
            self.addCleanup(setattr, guard, name, getattr(guard, name))
        guard.gateway = lambda: b"192.0.2.1"
        self.health = guard.GatewayCheck()

    def check(self, ctrl, reachable):
        guard.reachable = lambda host: reachable
        self.health.next_check = 0
        return self.health.check(ctrl, STATUS, ctrl.live)

    def test_recovery_avoids_the_dead_ap_and_runs_once(self):
        ctrl = Supplicant(-90, {})
        self.assertFalse(self.check(ctrl, True))
        self.assertTrue(self.check(ctrl, False))
        self.assertEqual(ctrl.actions, [b"BSSID_IGNORE " + CURRENT, b"REASSOCIATE"])
        self.assertFalse(self.check(ctrl, False))
        self.assertEqual(len(ctrl.actions), 2)

    def test_weak_link_is_probed_on_every_poll(self):
        ctrl = Supplicant(-82, {})
        self.check(ctrl, True)
        guard.reachable = lambda host: False
        with mock.patch.object(guard.time, "monotonic", return_value=guard.time.monotonic() + 2.1):
            self.assertTrue(self.health.check(ctrl, STATUS, ctrl.live))

    def test_new_ap_must_pass_data_even_with_a_strong_signal(self):
        ctrl = Supplicant(-57, {})
        self.check(ctrl, True)
        self.health.roamed()
        self.assertTrue(self.check(ctrl, False))
        self.assertEqual(ctrl.actions[-1], b"REASSOCIATE")

        ctrl = Supplicant(-57, {})
        self.health = guard.GatewayCheck()
        self.check(ctrl, True)
        self.health.roamed()
        self.assertFalse(self.check(ctrl, True))   # the new AP works
        self.assertFalse(self.check(ctrl, False))  # later loss needs a weak signal
        self.assertEqual(ctrl.actions, [])

    def test_no_recovery_without_evidence_of_a_dead_link(self):
        ctrl = Supplicant(-90, {})
        self.assertFalse(self.check(ctrl, False))  # never verified
        self.check(ctrl, True)
        self.assertFalse(self.check(ctrl, None))   # probe tool failed
        ctrl.live = -70
        self.assertFalse(self.check(ctrl, False))  # usable signal
        self.assertEqual(ctrl.actions, [])


class MonitorTest(unittest.TestCase):
    def run_monitor(self, ctrl, statuses):
        states = iter(statuses)
        ctrl.status = next(states)

        def advance(seconds):
            clock.return_value += seconds
            ctrl.status = next(states)

        with mock.patch.object(guard.time, "monotonic", return_value=100) as clock, \
                mock.patch.object(guard.time, "sleep", advance), \
                self.assertRaises(StopIteration):
            guard.monitor(ctrl, manage_bgscan=False)

    def test_post_roam_recovery_requires_the_same_verified_network(self):
        offline = {b"wpa_state": b"DISCONNECTED"}
        target = {**STATUS, b"bssid": OTHER}
        router = b"192.0.2.1"
        for gap, missed_polls, changes, host, recover in (
            (0, 0, {}, router, True),
            (2, 0, {}, router, True),
            (0, 1, {}, router, True),
            (2, 1, {}, router, True),
            (0, 16, {}, router, False),
            (28, 2, {}, router, False),
            (2, 0, {b"bssid": CURRENT}, router, False),
            (2, 0, {b"id": b"2"}, router, False),
            (2, 0, {b"ssid": b"other"}, router, False),
            (2, 0, {b"ip_address": b"192.0.2.3"}, router, False),
            (2, 0, {}, b"192.0.2.254", False),
            (60, 0, {}, router, False),
        ):
            with self.subTest(gap=gap, missed_polls=missed_polls, changes=changes, host=host):
                ctrl = Supplicant(-57, {})
                # The new AP can report COMPLETED before the driver has an RSSI.
                ctrl.signal_replies = iter([b"RSSI=-57"] + [b"FAIL"] * missed_polls)
                states = [STATUS] + [offline] * (gap // 2)
                states += [{**target, **changes}] * (missed_polls + 3)
                # Only the initial association passes data.
                def gateway():
                    return router if ctrl.status is STATUS else host

                with mock.patch.object(guard, "gateway", gateway), \
                        mock.patch.object(guard, "reachable", lambda _: ctrl.status is STATUS):
                    self.run_monitor(ctrl, states)
                expected = [b"BSSID_IGNORE " + OTHER, b"REASSOCIATE"] if recover else []
                self.assertEqual(ctrl.actions, expected)

    def test_idle_and_manual_disconnect_do_not_start_scans(self):
        ctrl = Supplicant(-55, {})
        offline = {b"wpa_state": b"DISCONNECTED"}
        with mock.patch.object(guard, "gateway", return_value=None), \
                mock.patch.object(guard.subprocess, "run") as trigger:
            self.run_monitor(ctrl, [offline] * 12 + [STATUS] + [offline] * 12)
            trigger.assert_not_called()
            self.assertEqual(ctrl.actions, [])

    def test_guard_changes_bgscan_only_when_config_writes_are_disabled(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        primary, runtime = root / "primary.conf", root / "policy.conf"
        policy = PATH.parents[3] / "etc/aico/wifi-roaming.conf"
        ctrl = Supplicant(-55, {})
        sock = self.enterContext(mock.patch.object(guard.socket, "socket"))
        sock.return_value.__enter__.return_value = ctrl
        ctrl.bind = ctrl.connect = mock.Mock()
        self.enterContext(mock.patch.object(guard, "POLICY", runtime))
        self.enterContext(mock.patch.object(guard, "gateway", return_value=None))
        self.enterContext(mock.patch.object(guard.time, "sleep", side_effect=StopIteration))
        def prepare(config):
            primary.write_text(config)
            subprocess.run([PATH.with_name("aico-wifi-roaming"), primary, policy, runtime], check=True)

        for writable, live in ((True, b"1"), (True, b"0"), (False, b"1"), (False, b"FAIL"), (False, b"0")):
            ctrl.actions.clear()
            ctrl.update_config = live
            prepare(f"update_config={int(writable)}\n")
            with mock.patch.object(sys, "argv", ["guard"]), self.assertRaises(StopIteration):
                guard.main()
            with mock.patch.object(sys, "argv", ["guard", "--restore"]):
                guard.main()
            expected = []
            if not writable and live == b"0":
                expected = [b"SET bgscan " + guard.EMERGENCY, b"SET bgscan " + guard.NATIVE]
            self.assertEqual(ctrl.actions, expected)

        for override in ("freq_list=2412", "passive_scan=1", 'bgscan="simple:15:-65:600"'):
            prepare(override + "\n")
            sock.reset_mock()
            guard.main()
            sock.assert_not_called()


if __name__ == "__main__":
    unittest.main()
