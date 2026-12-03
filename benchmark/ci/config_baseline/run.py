#!/usr/bin/env python3
"""Config Web baseline: user-facing configuration cases without a board.

Usage:
  python3 benchmark/ci/config_baseline/run.py --image IMAGE --seed AGENT_TOML --out DIR

IMAGE is the benchmark daemon image (benchmark/docker/Dockerfile.agent-daemon*);
its `daemon` binary serves Config Web. SEED is an agent.toml with working
provider keys (see README.md)
it never leaves the runner, and no key is
printed. Writes DIR/results.json and DIR/summary.md. Exit status: 0 when every case
passes (known issues aside), 1 when a case fails, 2 when the run could not
start, 3 when nothing failed but a saved key is unusable (see preflight.py).
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
import traceback
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import backup_cases
import pc_cases
import preflight
import voice
from common import Container, Results, secrets_in

REPO = Path(__file__).resolve().parents[3]

# Failures that match a tracked product bug. They are reported, do not fail the
# run, and show as PASS once fixed (then remove the entry).
KNOWN_ISSUES = {
    "A-12": "PATCH can delete the in-use model provider; only the UI blocks it",
    "B-05": "TTS test uses the saved record key instead of the submitted key",
    "B-11": "STT test without audio only builds the client, so a wrong key passes",
}


def summary_markdown(rec: Results, elapsed: float, image: str) -> str:
    rows = rec.rows
    counts = {tag: sum(1 for r in rows if r["result"] == tag) for tag in ("PASS", "FAIL", "KNOWN", "KEY")}
    if counts["FAIL"]:
        verdict = "failed"
    elif rec.bad_keys:
        verdict = "incomplete: a saved key is unusable"
    else:
        verdict = "passed"
    lines = [f"## Config Web baseline {verdict}", ""]
    if rec.bad_keys:
        lines += ["> [!WARNING]",
                  "> **Key problem on the benchmark runner, not in this pull request.** The key preflight was rejected for:"]
        lines += [f"> - `{name}`: {error.replace(chr(10), ' ')[:200]}" for name, error in rec.bad_keys.items()]
        lines += ["> ",
                  "> Cases that need these keys are marked `KEY` and do not count as failures. Replace the key in",
                  "> `~/config-baseline/agent.toml` on the runner (see `benchmark/ci/config_baseline/README.md`), then rerun.",
                  ""]
    lines += [
        f"{counts['PASS']} passed, {counts['FAIL']} failed, {counts['KNOWN']} known issues, "
        f"{counts['KEY']} blocked by a key ({elapsed:.0f}s, image `{image}`).",
        "",
    ]
    if rec.preflight:
        lines += ["Key preflight: " + ", ".join(f"{k} {'ok' if v == 'ok' else 'unusable' if k in rec.bad_keys else 'error'}"
                                               for k, v in rec.preflight.items()), ""]
    lines += [
        "| Case | Priority | Result | Check | Detail |",
        "| --- | --- | --- | --- | --- |",
    ]
    order = {"FAIL": 0, "KEY": 1, "KNOWN": 2, "PASS": 3}
    for r in sorted(rows, key=lambda r: (order[r["result"]], r["id"])):
        detail = r["detail"].replace("|", "\\|").replace("\n", " ")[:160]
        lines.append(f"| {r['id']} | {r['priority']} | {r['result']} | {r['name']} | {detail} |")
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("--image", required=True)
    parser.add_argument("--seed", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--prefix", default=f"aico-config-baseline-{os.getpid()}")
    parser.add_argument("--tts-provider", default="alicloud", help="TTS record used for the loopback")
    parser.add_argument("--groups", default="model,voice,mode,common,backup")
    args = parser.parse_args()

    if not args.seed.is_file():
        print(f"seed configuration not found: {args.seed}", file=sys.stderr)
        return 2
    seed = args.seed.read_bytes()
    factory = (REPO / "docker" / "dev" / "agent.toml").read_bytes()
    groups = set(args.groups.split(","))
    args.out.mkdir(parents=True, exist_ok=True)
    rec = Results(KNOWN_ISSUES, preflight.CASE_NEEDS, secrets_in(seed))
    started = time.time()
    containers: list[Container] = []

    def guarded(group: str, fn, *fn_args) -> None:
        try:
            fn(*fn_args)
        except Exception:  # one broken group must not hide the others
            rec.error(group, traceback.format_exc(limit=3))

    try:
        if groups & {"model", "voice", "mode", "common"}:
            pc = Container(f"{args.prefix}-pc", args.image, "container", seed)
            containers.append(pc)
            pc.start()
            guarded("preflight", preflight.run, pc, rec, args.tts_provider)
            if "model" in groups:
                guarded("A", pc_cases.run_model_cases, pc, rec)
            if "voice" in groups:
                guarded("B", voice.run_cases, pc, rec, args.tts_provider, "今天天气很好，我们去公园散步吧。", "天气")
            if "mode" in groups:
                guarded("C", pc_cases.run_mode_cases, pc, rec)
            if "common" in groups:
                guarded("E", pc_cases.run_common_cases, pc, rec, seed)
        if "backup" in groups:
            a = Container(f"{args.prefix}-board-a", args.image, "board", seed)
            b = Container(f"{args.prefix}-board-b", args.image, "board", factory)
            containers += [a, b]
            a.start()
            b.start()
            guarded("D", backup_cases.run_cases, a, b, rec)
    except Exception:
        rec.error("setup", traceback.format_exc(limit=3))
    finally:
        # Agent logs stay on the runner side of the container and are not kept:
        # the artifacts of this public repository are world-readable.
        for c in containers:
            c.remove()

    elapsed = time.time() - started
    (args.out / "results.json").write_text(json.dumps(rec.rows, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    summary = summary_markdown(rec, elapsed, args.image)
    (args.out / "summary.md").write_text(summary, encoding="utf-8")
    print("\n" + summary)
    (args.out / "key_problems.json").write_text(json.dumps(rec.bad_keys, ensure_ascii=False) + "\n", encoding="utf-8")
    if not rec.rows:
        return 2
    if rec.failed():
        return 1
    return 3 if rec.bad_keys else 0


if __name__ == "__main__":
    sys.exit(main())
