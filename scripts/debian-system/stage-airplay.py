#!/usr/bin/env python3
"""Stage the headless UxPlay runtime from APT-verified armhf packages."""

import argparse
from pathlib import Path
import re
import shutil
import subprocess

MULTIARCH = Path("usr/lib/arm-linux-gnueabihf")
RUNTIME = Path("usr/lib/aico/airplay")
PLUGINS = (
    "app", "audioconvert", "audioparsers", "audioresample", "autodetect",
    "coreelements", "jpeg", "libav", "multipart", "playback", "rtp", "rtpmanager",
    "typefindfunctions", "udp", "videoconvertscale", "videoparsersbad", "videotestsrc",
)
LIMIT = 110 * 1024 * 1024


def needed(path):
    elf = subprocess.check_output(["readelf", "-hWd", path], text=True)
    if not re.search(r"Machine:\s+ARM\s*$", elf, re.M):
        raise ValueError(f"Expected ARM ELF: {path}")
    return re.findall(r"\(NEEDED\).*?\[([^]]+)\]", elf)


def select(root, packages):
    # Plugin discovery uses dlopen, so ELF imports alone cannot identify the seeds.
    seeds = {
        "bin/uxplay": "usr/bin/uxplay",
        "bin/gst-launch-1.0": "usr/bin/gst-launch-1.0",
        "bin/gst-inspect-1.0": "usr/bin/gst-inspect-1.0",
        "bin/gst-plugin-scanner": MULTIARCH / "gstreamer1.0/gstreamer-1.0/gst-plugin-scanner",
    }
    for plugin in PLUGINS:
        name = f"libgst{plugin}.so"
        seeds[f"plugins/{name}"] = MULTIARCH / "gstreamer-1.0" / name

    files = {}
    for target, relative in seeds.items():
        matches = list(packages.glob(f"*/{relative}"))
        if len(matches) != 1:
            raise ValueError(f"Expected one provider of {relative}, found {matches}")
        files[target] = matches[0]

    # BLAS and LAPACK normally install their sonames via update-alternatives.
    libraries = {}
    for directory in (MULTIARCH, MULTIARCH / "blas", MULTIARCH / "lapack", "usr/lib"):
        for path in sorted(packages.glob(f"*/{directory}/*.so*")):
            libraries.setdefault(path.name, []).append(path)
    pending = list(files.values())
    while pending:
        path = pending.pop()
        for name in needed(path):
            if Path(name).name != name:
                raise ValueError(f"Unexpected dependency {name} in {path}")
            target = f"lib/{name}"
            if target in files or any((root / d / name).is_file() for d in (MULTIARCH, "usr/lib")):
                continue
            matches = libraries.get(name, [])
            if len(matches) != 1:
                raise ValueError(f"Cannot resolve {name} needed by {path}: {matches}")
            files[target] = matches[0]
            pending.append(matches[0])
    return files


def stage(root, packages, archives):
    files = select(root, packages)
    runtime = root / RUNTIME
    runtime.mkdir(parents=True)
    owners = set()
    for relative, src in sorted(files.items()):
        owner = src.relative_to(packages).parts[0]
        if not src.resolve().is_relative_to((packages / owner).resolve()):
            raise ValueError(f"Unexpected package link: {src}")
        owners.add(owner)
        dst = runtime / relative
        dst.parent.mkdir(exist_ok=True)
        shutil.copyfile(src, dst)
        dst.chmod(0o755 if relative.startswith("bin/") else 0o644)

    # Preserve Debian notices and the exact source package inventory for SPDX.
    doc = runtime / "copyright"
    doc.mkdir()
    with (runtime / "packages.tsv").open("w", encoding="utf-8") as out:
        for owner in sorted(owners):
            archive, = archives.glob(f"{owner}_*.deb")
            fmt = r"${Package}\t${Version}\t${Architecture}\t${source:Package}\t${Maintainer}\n"
            row = subprocess.check_output(["dpkg-deb", "-W", f"--showformat={fmt}", archive], text=True)
            package, _, architecture, _, _ = row.split("\t")
            if package != owner or architecture != "armhf":
                raise ValueError(f"Unexpected media package: {row}")
            out.write(row)
            directory = packages / owner / "usr/share/doc" / owner
            if directory.is_symlink():
                # GCC runtime packages share the installed gcc-*-base notices.
                target = directory.readlink().name
                directory = root / "usr/share/doc" / target
                if not directory.is_dir():
                    directory = packages / target / "usr/share/doc" / target
            shutil.copyfile(directory / "copyright", doc / owner)
    size = sum(p.stat().st_size for p in runtime.rglob("*") if p.is_file())
    if size > LIMIT:
        raise ValueError(f"AirPlay exceeds 110 MiB: {size} bytes")
    print(f"AirPlay: {len(files)} files from {len(owners)} packages, {size} bytes")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("root", type=Path)
    parser.add_argument("packages", type=Path)
    parser.add_argument("archives", type=Path)
    args = parser.parse_args()
    stage(args.root, args.packages, args.archives)
