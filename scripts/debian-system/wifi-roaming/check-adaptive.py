"""Exercise the same decisions as the optional gateway monitor, without a radio."""
import unittest
from unittest.mock import patch

import adaptive
from adaptive import Delivery, Policy, delivery

GOOD = Delivery(0.04, 0.22, 0)
BAD = Delivery(1.25, 1.25, 0)
LOSS = Delivery(0.02, 0.42, 6)


class RecoveryTests(unittest.TestCase):
    def test_window_edges_and_duplicates(self):
        # One missing response extends ping's deadline, not the last send.
        replies = [(n, 0.25 * (n - 1) + 0.01) for n in range(1, 26) if n != 2]
        result = delivery(replies + [(1, 6.1), (26, 6.5), (27, 6.8)], 7.0)
        self.assertEqual(result.missing, 1)
        self.assertTrue(result.good)
        self.assertIsNone(delivery([], 7.0))
        self.assertIsNone(delivery(replies, 8.5))
        self.assertTrue(delivery([(i, 5.1 + (i - 21) * 0.25) for i in range(21, 26)], 6.2).poor)
        self.assertTrue(delivery(replies[:9], 7.0).poor)

    def test_iputils_deadline_can_send_extra_probes(self):
        # Seven early misses. Later sequence numbers cannot replace them.
        lines = [f"64 bytes from 192.0.2.1: icmp_seq={n} ttl=64 time=2 ms"
                 for n in range(8, 28)]
        lines.append("27 packets transmitted, 20 received, 25.9259% packet loss")
        with patch.object(adaptive.subprocess, "Popen") as run, \
                patch.object(adaptive, "replies", return_value=lines), \
                patch.object(adaptive.time, "monotonic",
                             side_effect=[0] + [n / 4 for n in range(8, 28)] + [7]):
            run.return_value.__enter__.return_value.returncode = 1
            measured = adaptive.measure("192.0.2.1")
        self.assertEqual(measured.missing, 7)
        self.assertTrue(measured.poor)

    def test_trial_requires_two_bad_visits_then_actual_improvement(self):
        for outcome, width, keep in [(BAD, 20, False), (GOOD, 80, False),
                                     (None, 20, False), (GOOD, 20, True)]:
            with self.subTest(outcome=outcome, width=width):
                p = Policy()
                self.assertFalse(p.observe(1, -76, 80, False, BAD, 0))
                self.assertTrue(p.observe(1, -78, 80, False, LOSS, 15))
                self.assertEqual(p.observe(1, -80, width, True, outcome, 30), keep)
                self.assertEqual(p.observe(1, -80, 20, True, GOOD, 45), keep)
                self.assertFalse(p.observe(1, -80, 20, True, GOOD, 60))

    def test_incomparable_or_stale_history(self):
        for visit in [(2, -76, 80, False, BAD, 1), (1, -82, 80, False, BAD, 1),
                      (1, -76, 40, False, BAD, 1), (1, -76, 80, False, BAD, 300),
                      (1, -76, 20, False, BAD, 1), (1, -76, 80, False, GOOD, 1)]:
            with self.subTest(visit=visit):
                p = Policy()
                self.assertFalse(p.observe(1, -76, 80, False, BAD, 0))
                self.assertFalse(p.observe(*visit))

    def test_interrupted_measurement_cannot_trigger_a_trial(self):
        p = Policy()
        responses = ["1 7 3 5180 -80 0", "1 7 3 5180 -80 0",
                     "2 7 3 5180 -80 0", "3 7 3 5180 -80 0"]
        with patch.object(adaptive, "request", side_effect=responses) as ctrl, \
                patch.object(adaptive, "gateway", return_value="192.0.2.1"), \
                patch.object(adaptive, "measure", return_value=BAD), \
                patch.object(adaptive, "link", return_value=(5180, 80, -80, "3")), \
                patch("builtins.print"):
            adaptive.sample(None, p)
            adaptive.sample(None, p)
            self.assertEqual(ctrl.call_count, 4)
            self.assertFalse(next(iter(p.trials.values())).narrow)


if __name__ == "__main__":
    unittest.main()
