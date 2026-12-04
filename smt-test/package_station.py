#!/usr/bin/env python3
"""Pack the SMT test station into a zip for a station PC.

    python3 smt-test/package_station.py [--out DIR]

Besides smt-test/ the station reads a few files from elsewhere in the
repository: the board scripts it uploads, aico-power, and Rockchip's
upgrade_tool for each host system (with the Rockusb driver installer for
Windows). The zip keeps their repository paths, so the station runs from the
unpacked folder unchanged. Files come from the working tree; the zip name
carries `git describe`, with -dirty when the tree has local changes.
"""
import argparse
import os
import subprocess
import sys
import zipfile

REPO_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
ROOT = "aico-smt-station"
# Tracked files under these paths go into the zip.
PATHS = [
    "smt-test",
    "scripts/board",
    "overlay-debian/usr/bin/aico-power",
    "upgrade_tool/config.ini",
    "upgrade_tool/upgrade_tool",
    "pico-sdk/tools/linux/Linux_Upgrade_Tool/config.ini",
    "pico-sdk/tools/linux/Linux_Upgrade_Tool/upgrade_tool",
    "pico-sdk/tools/windows/SocToolKit/bin/windows/upgrade_tool.exe",
    "pico-sdk/tools/windows/DriverAssitant_v5.12.zip",
]
SKIP = ("smt-test/tests/", "smt-test/package_station.py")


def git(*args):
    return subprocess.run(["git", *args], cwd=REPO_DIR, check=True, capture_output=True).stdout


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", default=os.path.join(REPO_DIR, "smt-test", "dist"),
                        help="output folder (default: smt-test/dist)")
    args = parser.parse_args()

    names = [name for name in git("ls-files", "-z", "--", *PATHS).decode().split("\0")
             if name and not name.startswith(SKIP)]
    for path in PATHS:
        if not any(name == path or name.startswith(path + "/") for name in names):
            sys.exit(f"{path} is not tracked in this checkout")
    version = git("describe", "--always", "--dirty").decode().strip()
    os.makedirs(args.out, exist_ok=True)
    target = os.path.join(args.out, f"{ROOT}-{version}.zip")
    with zipfile.ZipFile(target, "w", zipfile.ZIP_DEFLATED) as archive:
        for name in sorted(names):
            path = os.path.join(REPO_DIR, name)
            if not os.path.isfile(path):
                sys.exit(f"{name} is tracked but missing from the working tree")
            archive.write(path, f"{ROOT}/{name}")
    print(f"{target} ({len(names)} files, {os.path.getsize(target) / 1e6:.1f} MB)")


if __name__ == "__main__":
    main()
