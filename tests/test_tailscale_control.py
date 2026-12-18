"""Exercise service intent persistence without changing the host's networking."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
HELPER = ROOT / "overlay-debian/usr/lib/aico/aico-tailscale-control"


class TailscaleControlTest(unittest.TestCase):
    def test_disconnect_is_idempotent_and_reconnect_preserves_identity(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            calls = root / "calls"
            control = root / "systemctl"
            control.write_text(f'#!/bin/sh\nprintf "%s %s\\n" "$1" "$2" >> "{calls}"\n')
            control.chmod(0o755)
            state = root / "state"
            env = {**os.environ, "AICO_SYSTEMCTL_BIN": str(control), "AICO_TAILSCALE_STATE_DIR": str(state)}
            run = lambda action: subprocess.run([str(HELPER), action], env=env, check=True, capture_output=True)
            run("stop")
            run("start")
            self.assertEqual((state / "enabled").read_text(), "1\n")
            self.assertEqual(state.stat().st_mode & 0o777, 0o700)
            self.assertEqual((state / "enabled").stat().st_mode & 0o777, 0o600)
            (state / "tailscaled.state").write_text("private-node-key")
            run("stop")
            run("stop")
            self.assertFalse((state / "enabled").exists())
            self.assertEqual((state / "tailscaled.state").read_text(), "private-node-key")
            run("start")
            self.assertEqual((state / "tailscaled.state").read_text(), "private-node-key")
            self.assertEqual(calls.read_text().splitlines(), [f"{action} aico-tailscale.service" for action in ("stop", "start", "stop", "stop", "start")])

    def test_service_failure_is_reported_but_cannot_reenable_autostart(self):
        for action in ("start", "stop"):
            with self.subTest(action=action), tempfile.TemporaryDirectory() as directory:
                self.check_service_failure(Path(directory), action)

    def check_service_failure(self, root, action):
        state = root / "state"
        state.mkdir()
        (state / "enabled").write_text("1")
        (state / "tailscaled.state").write_text("private-node-key")
        control = root / "systemctl"
        control.write_text("#!/bin/sh\nexit 7\n")
        control.chmod(0o755)
        env = {**os.environ, "AICO_SYSTEMCTL_BIN": str(control), "AICO_TAILSCALE_STATE_DIR": str(state)}
        result = subprocess.run([str(HELPER), action], env=env, capture_output=True)
        self.assertEqual(result.returncode, 7)
        self.assertFalse((state / "enabled").exists())
        self.assertEqual((state / "tailscaled.state").read_text(), "private-node-key")


if __name__ == "__main__":
    unittest.main()
