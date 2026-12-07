#!/usr/bin/env python3
"""Assemble a firmware bundle for the station's 固件烧录 tab.

    python3 smt-test/make_bundle.py OUT_DIR \\
        [--rv1106 DIR] [--mcu DIR] [--gx8002 DIR]

Each source is the checkout that built the images, or any folder holding
the same files: the build outputs are looked up at their usual paths inside
the checkout first and then at the top of the folder, so outputs copied back
from a build host work too. A bundle may hold any subset of the three
targets. See "Firmware bundle" in smt-test/README.md for the build commands.

OUT_DIR must not exist yet. The script copies the files, checks them the way
the station does, and writes SHA256SUMS at the top and BUILD_INFO.txt in
each target folder.
"""
import argparse
import datetime
import hashlib
import json
import os
import shutil
import subprocess
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from smt_test import flash  # noqa: E402  (bundle paths and tool hashes)

# Per target: (bundle path, file name, folders searched in the source, required).
# Paths are relative to the source; "." is the top of the folder.
FILES = {
    "rv1106": [
        (flash.RV_IMAGE, "update.img", ("output/debian/image", "."), True),
        (flash.RV_FACTORY_IMAGE, "update-factory-test.img",
         ("output/debian-system/image-factory-test", "."), False),
        ("rv1106/build-metadata.json", "build-metadata.json",
         ("output/debian-system", "output/debian/image", "."), False),
    ],
    "mcu": [
        (flash.MCU_IMAGE, "aico-power-hub.bin", ("build/firmware", "."), True),
        ("mcu/aico-power-hub.elf", "aico-power-hub.elf", ("build/firmware", "."), True),
        ("mcu/aico-power-hub.hex", "aico-power-hub.hex", ("build/firmware", "."), False),
        ("mcu/aico-power-hub.map", "aico-power-hub.map", ("build/firmware", "."), False),
        ("mcu/" + flash.PACK_NAME, flash.PACK_NAME, ("third_party/packs", "."), True),
    ],
    "gx8002": [
        (flash.GX_IMAGE, "mcu_nor.bin", ("output", "."), True),
        ("gx8002/mcu.elf", "mcu.elf", ("output", "."), False),
        ("gx8002/build.config", ".config", (".",), False),
        ("gx8002/build.config", "build.config", (".",), False),
        ("gx8002/bootx", "bootx", ("tools/bootx", "."), True),
    ],
}
# Files the station checks against a fixed hash.
PINNED = {"mcu/" + flash.PACK_NAME: flash.PACK_SHA256, "gx8002/bootx": flash.BOOTX_SHA256}
DESCRIPTION = {
    "rv1106": "RV1106 Debian image (aico-link, debian_build.sh)",
    "mcu": "GD32L235 power-hub firmware (aico-mcu, scripts/build.sh)",
    "gx8002": "GX8002 wake-word firmware (gx8002-lvp-tws, aico_link_sch_v2 preset)",
}
GX_PRESET = "configs/aico_link_sch_v2.config"


def sha256_file(path):
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def git(source, *args):
    try:
        result = subprocess.run(["git", "-C", source, *args], capture_output=True, text=True, timeout=30)
    except OSError:
        return None
    return result.stdout.strip() if result.returncode == 0 else None


def public_url(url):
    """The remote without any user name, password or token in it. Only the
    text before the last "@" of the host part goes; the host and port stay
    as written, so nothing is parsed that could fail. An "@" still left
    after that may end a password holding an unencoded "/", "?" or "#",
    so such a remote is withheld rather than guessed at."""
    scheme, sep, rest = url.partition("://")
    if not sep or (scheme.lower() == "file" and rest.startswith("/")):
        return url  # scp-style git@host:path and file:///path carry no secret
    cut = min((rest.find(c) for c in "/?#" if c in rest), default=len(rest))
    public = f"{scheme}://{rest[:cut].rpartition('@')[2]}{rest[cut:]}"
    return "withheld (the URL may hold credentials)" if "@" in public else public


def source_lines(source):
    """Where the files came from: the checkout's commit, or the plain folder.
    Only a folder that is itself the top of a checkout counts: git also finds
    an enclosing repository, whose commit says nothing about copied files."""
    lines = [f"Source:  {os.path.abspath(source)}"]
    top = git(source, "rev-parse", "--show-toplevel")
    commit = git(source, "rev-parse", "HEAD")
    if top is None or commit is None or os.path.realpath(top) != os.path.realpath(source):
        return lines + ["Git:     not a git checkout; see build-metadata or the build log for the commit"]
    remote = git(source, "remote", "get-url", "origin")
    remote = public_url(remote) if remote else "no origin"
    branch = git(source, "rev-parse", "--abbrev-ref", "HEAD") or "?"
    dirty = git(source, "status", "--porcelain", "--untracked-files=no")
    return lines + [f"Remote:  {remote}", f"Branch:  {branch}", f"Commit:  {commit}",
                    "Tree:    " + ("local changes (files differ from the commit)" if dirty else "clean")]


def find(source, name, folders):
    for folder in folders:
        path = os.path.join(source, folder, name)
        if os.path.isfile(path):
            return path
    return None


def problems(target, copied):
    """The station's own checks of a copied image; empty when it would accept it."""
    found = []
    if target == "mcu":
        with open(copied[flash.MCU_IMAGE], "rb") as handle:
            problem = flash.mcu_image_problem(handle.read())
        if problem:
            found.append(f"{flash.MCU_IMAGE}: {problem}")
    if target == "gx8002":
        size = os.path.getsize(copied[flash.GX_IMAGE])
        if not 0 < size <= flash.GX_IMAGE_LIMIT:
            found.append(f"{flash.GX_IMAGE}: {size} bytes, not within 1..{flash.GX_IMAGE_LIMIT}")
    for relative, expected in PINNED.items():
        if relative in copied and sha256_file(copied[relative]) != expected:
            found.append(f"{relative}: SHA-256 differs from the version the station accepts")
    return found


def config_lines(path):
    with open(path, encoding="utf-8", errors="replace") as handle:
        return {line.strip() for line in handle if line.startswith("CONFIG_")}


def gx_preset_note(source, copied):
    """GX8002: whether the bundled .config matches the board preset. The
    checkout's .config is whatever was configured last, e.g. a diagnostics
    build, and the station flashes any image it is given."""
    preset = os.path.join(source, GX_PRESET)
    config = copied.get("gx8002/build.config")
    if not config:
        return "Config:  WARNING: no .config or build.config in the source; not checked against the preset"
    if not os.path.isfile(preset):
        return f"Config:  WARNING: {GX_PRESET} not in the source; not checked against the preset"
    if config_lines(config) == config_lines(preset):
        return f"Config:  matches {GX_PRESET}"
    return f"Config:  WARNING: differs from {GX_PRESET}; rebuild with that preset for production boards"


def add_target(out, target, source):
    copied, missing = {}, []
    for relative, name, folders, required in FILES[target]:
        if relative in copied:
            continue
        path = find(source, name, folders)
        if path is None:
            if required:
                missing.append(f"{name} (looked in {', '.join(folders)})")
            continue
        destination = os.path.join(out, relative)
        os.makedirs(os.path.dirname(destination), exist_ok=True)
        print(f"  {relative}  <-  {path}", flush=True)
        shutil.copy2(path, destination)
        copied[relative] = destination
    if missing:
        raise SystemExit(f"{target}: missing in {source}: " + "; ".join(missing))
    found = problems(target, copied)
    if found:
        raise SystemExit(f"{target}: the station would reject this bundle:\n  " + "\n  ".join(found))
    if "gx8002/bootx" in copied:
        os.chmod(copied["gx8002/bootx"], 0o755)
    note = gx_preset_note(source, copied) if target == "gx8002" else None
    if note and "WARNING" in note:
        print(f"  {note}", file=sys.stderr, flush=True)
    info = [DESCRIPTION[target], *source_lines(source), *([note] if note else []),
            "Bundled: " + datetime.datetime.now().astimezone().isoformat(timespec="seconds"), "Files:"]
    info += [f"  {os.path.relpath(path, os.path.join(out, target))}  {os.path.getsize(path)} bytes"
             for relative, path in sorted(copied.items())]
    with open(os.path.join(out, target, "BUILD_INFO.txt"), "w", encoding="utf-8") as handle:
        handle.write("\n".join(info) + "\n")
    return [relative for relative in copied if relative in (
        flash.MCU_IMAGE, flash.GX_IMAGE, flash.RV_IMAGE, flash.RV_FACTORY_IMAGE)]


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("out", help="bundle folder to create (must not exist)")
    for target in flash.TARGETS:
        parser.add_argument(f"--{target}", metavar="DIR", help=f"checkout or folder with the {target} build outputs")
    args = parser.parse_args(argv)
    sources = {target: getattr(args, target) for target in flash.TARGETS if getattr(args, target)}
    if not sources:
        parser.error("give at least one of --rv1106, --mcu, --gx8002")
    for target, source in sources.items():
        if not os.path.isdir(source):
            parser.error(f"--{target}: {source} is not a folder")
    if os.path.exists(args.out):
        parser.error(f"{args.out} already exists; choose a new folder")

    os.makedirs(args.out)
    images = []
    try:
        for target, source in sources.items():
            print(f"{target}:", flush=True)
            images += add_target(args.out, target, source)
        lines = [f"{sha256_file(os.path.join(args.out, relative))}  {relative}" for relative in sorted(images)]
        with open(os.path.join(args.out, "SHA256SUMS"), "w", encoding="utf-8") as handle:
            handle.write("\n".join(lines) + "\n")
    except BaseException:
        shutil.rmtree(args.out, ignore_errors=True)
        raise
    overview = flash.bundle_overview(os.path.abspath(args.out))
    print(f"Bundle ready: {os.path.abspath(args.out)}")
    print(json.dumps(overview, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
