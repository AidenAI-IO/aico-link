import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


ROOT = Path(__file__).resolve().parents[1]
SYSTEM = ROOT / "scripts/debian-system"
spec = importlib.util.spec_from_file_location("airplay", SYSTEM / "stage-airplay.py")
airplay = importlib.util.module_from_spec(spec)
spec.loader.exec_module(airplay)


class AirPlayRuntimeTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "root"
        self.packages = Path(temp.name) / "packages"
        self.libs = self.packages / "media" / airplay.MULTIARCH
        for binary in ("uxplay", "gst-launch-1.0", "gst-inspect-1.0"):
            self.write(self.packages / "media/usr/bin" / binary)
        self.write(self.libs / "gstreamer1.0/gstreamer-1.0/gst-plugin-scanner")
        for plugin in airplay.PLUGINS:
            self.write(self.libs / "gstreamer-1.0" / f"libgst{plugin}.so")
        self.write(self.root / airplay.MULTIARCH / "libc.so.6")
        self.write(self.libs / "libc.so.6")
        self.write(self.libs / "libcodec.so.1")
        self.write(self.libs / "blas/libblas.so.3")
        self.write(self.libs / "unused.so.1")
        imports = {
            "libgstlibav.so": ["libcodec.so.1"],
            "libcodec.so.1": ["libblas.so.3", "libc.so.6"],
            "libblas.so.3": ["libcodec.so.1"],
        }
        mock = patch.object(airplay, "needed", lambda path: imports.get(path.name, []))
        mock.start()
        self.addCleanup(mock.stop)

    @staticmethod
    def write(path):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch()

    def test_transitive_shared_objects_and_plugins(self):
        selected = airplay.select(self.root, self.packages)
        self.assertEqual({x for x in selected if x.startswith("lib/")},
                         {"lib/libcodec.so.1", "lib/libblas.so.3"})
        for name in ("videoparsersbad", "libav", "jpeg", "multipart", "coreelements"):
            self.assertIn(f"plugins/libgst{name}.so", selected)

    def test_missing_plugin(self):
        (self.libs / "gstreamer-1.0/libgstmultipart.so").unlink()
        with self.assertRaisesRegex(ValueError, "multipart"):
            airplay.select(self.root, self.packages)

    def test_ambiguous_and_missing_dependencies(self):
        extra = self.packages / "second" / airplay.MULTIARCH / "libcodec.so.1"
        self.write(extra)
        with self.assertRaisesRegex(ValueError, "libcodec"):
            airplay.select(self.root, self.packages)
        extra.unlink()
        (self.libs / "libcodec.so.1").unlink()
        with self.assertRaisesRegex(ValueError, "libcodec"):
            airplay.select(self.root, self.packages)

    def test_rootfs_uses_private_plugins(self):
        base = set((SYSTEM / "packages.list").read_text().splitlines())
        self.assertIn("avahi-daemon", base)
        self.assertFalse(any(p.startswith(("uxplay", "gstreamer1.0-")) for p in base))
        wrapper = ROOT / "overlay-debian/usr/local/bin/uxplay"
        self.assertTrue(wrapper.stat().st_mode & 0o111)
        self.assertIn(f"media=/{airplay.RUNTIME}", wrapper.read_text())


if __name__ == "__main__":
    unittest.main()
