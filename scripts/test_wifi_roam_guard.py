#!/usr/bin/env python3
"""Behaviour tests for aico-wifi-roam-guard against a scripted supplicant."""

from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
from pathlib import Path
import sys
import unittest
import unittest.mock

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
        self.actions = []

    def settimeout(self, _):
        pass

    def send(self, command):
        verb = command.split()[0]
        if verb == b"STATUS":
            self.reply = b"\n".join(k + b"=" + v for k, v in STATUS.items())
        elif verb == b"GET_NETWORK":
            self.reply = b"FAIL"
        elif verb == b"SIGNAL_POLL":
            self.reply = b"RSSI=%d" % self.live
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
        self.addCleanup(setattr, guard, "survey", guard.survey)
        guard.survey = lambda ctrl, frequencies: True

    def test_live_signal_overrides_the_scan_entry_of_the_current_ap(self):
        ctrl = Supplicant(-90, {CURRENT: (b"5180", -74), OTHER: (b"2422", -72)})
        self.assertEqual(guard.evaluate(ctrl, STATUS, None), "rescan")
        self.assertEqual(ctrl.actions, [b"SCAN bssid=" + OTHER + b" freq=2422"])

    def test_marginal_or_stale_candidates_are_not_requested(self):
        for level, age in ((-74, 0), (-60, 5)):
            ctrl = Supplicant(-80, {OTHER: (b"2422", level)}, {OTHER: age})
            self.assertEqual(guard.evaluate(ctrl, STATUS, None), "hold")
            self.assertEqual(ctrl.actions, [])

    def test_return_is_confirmed_only_while_the_link_works(self):
        for works, action in ((True, "confirm"), (False, "rescan")):
            ctrl = Supplicant(-82, {OTHER: (b"2422", -70)})
            self.assertEqual(guard.evaluate(ctrl, STATUS, None, OTHER, lambda: works), action)
            self.assertEqual(len(ctrl.actions), action == "rescan")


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
        with unittest.mock.patch.object(guard.time, "monotonic",
                                        return_value=guard.time.monotonic() + 2.1):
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


class ReconnectTest(unittest.TestCase):
    def test_stalled_reconnect_is_resumed_without_flooding(self):
        ctrl = Supplicant(0, {})
        watch = guard.ReconnectWatch()
        with unittest.mock.patch.object(guard.time, "monotonic") as clock:
            for second in range(0, 16, 2):
                clock.return_value = 100 + second
                watch.poll(ctrl, {b"wpa_state": b"DISCONNECTED"})
            self.assertEqual(ctrl.actions, [b"SCAN", b"SCAN"])  # after 4 and 14 s

    def test_supplicant_progress_restarts_the_wait(self):
        ctrl = Supplicant(0, {})
        watch = guard.ReconnectWatch()
        with unittest.mock.patch.object(guard.time, "monotonic") as clock:
            for second, state in enumerate([b"DISCONNECTED", b"SCANNING", b"ASSOCIATING"] * 5):
                clock.return_value = 100 + 2 * second
                watch.poll(ctrl, {b"wpa_state": state})
        self.assertEqual(ctrl.actions, [])


if __name__ == "__main__":
    unittest.main()
