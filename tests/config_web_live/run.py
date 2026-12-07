#!/usr/bin/env python3
"""Config Web live tests: the settings users change most, against real providers.

Usage:
  python3 tests/config_web_live/run.py --daemon-binary PATH --seed-template \
      tests/config_web_live/seed.template.toml --out DIR

Throwaway containers run the Agent's `daemon` binary (built from this checkout,
mounted into a stock Python image) as Config Web plus Agent. The seed is an
agent.toml with real keys: --seed-template fills ${NAME} placeholders from the
environment (CI secrets and variables), --seed takes a finished file. Keys are
never printed or written to DIR. Writes DIR/results.json, DIR/summary.txt and
DIR/key_problems.json. Exit status: 0 when every case passes (known issues
aside), 1 when a case fails, 2 when the run could not start (including missing
secrets), 3 when nothing failed but a provider key is unusable.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import time
import traceback
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import backup_cases
import pc_cases
import preflight
import voice
from common import MIN_SECRET_LEN, Container, Results, secrets_in

REPO = Path(__file__).resolve().parents[2]
PLACEHOLDER = re.compile(r"\$\{([A-Z][A-Z0-9_]*)(?::-([^}]*))?\}")
SECRET_NAME = re.compile(r"(KEY|SECRET|TOKEN)")


def placeholder_names(path: Path) -> set[str]:
    return {m.group(1) for m in PLACEHOLDER.finditer(path.read_text(encoding="utf-8"))} if path.is_file() else set()

# Failures that match a tracked product bug. They are reported, do not fail the
# run, and show as PASS once fixed (then remove the entry).
KNOWN_ISSUES = {
    "A-12": "PATCH can delete the in-use model provider; only the UI blocks it",
    "B-05": "TTS test uses the saved record key instead of the submitted key",
}


def short(text: str, limit: int = 120) -> str:
    text = " ".join(text.split())
    return text if len(text) <= limit else text[: limit - 1] + "…"


def brief_error(text: str) -> str:
    """'401 Authentication Fails, ...' out of a provider's raw error."""
    code = re.search(r"\berror (\d{3})\b", text)
    message = re.search(r'"message"\s*:\s*"([^"]+)', text)
    if message:
        text = re.sub(r"\s*\(request_id[^)]*\)?", "", message.group(1))
        return short(f"{code.group(1) + ' ' if code else ''}{text}", 80)
    return short(re.sub(r"^\S+: |\[provider=[^\]]*\] ", "", text), 80)


def summary_text(rec: Results, elapsed: float) -> str:
    """Plain text in the style of the other CI jobs: one line when everything
    passed, otherwise a headline and one line per problem. Known issues are
    only in results.json."""
    fails = [r for r in rec.rows if r["result"] == "FAIL"]
    passed = sum(r["result"] == "PASS" for r in rec.rows)
    took = f"{elapsed:.0f}s"
    if not fails and not rec.bad_keys:
        return f"Successful in {took}\n"
    problems = [f"{len(fails)} failed"] if fails else []
    problems += [f"{name} key unusable" for name in rec.bad_keys]
    lines = [f"Failed in {took}: {', '.join(problems)}, {passed} passed"]
    for name, error in rec.bad_keys.items():
        blocked = [r["id"] for r in rec.rows if r["result"] == "KEY" and name in preflight.CASE_NEEDS.get(r["id"], ())]
        lines.append(f"KEY  {name}: update {preflight.KEY_SECRETS.get(name, name)} ({brief_error(error)})"
                     + (f"; blocks {', '.join(blocked)}" if blocked else ""))
    lines += [f"FAIL {r['id']} {r['name']}: {short(r['detail'])}" for r in fails]
    return "\n".join(lines) + "\n"


def annotate(summary: str) -> None:
    """A single error annotation with the headline, for the check page."""
    if os.environ.get("GITHUB_ACTIONS") == "true" and not summary.startswith("Successful"):
        print(f"::error title=Config Web live::{summary.splitlines()[0]}")


def render_seed(template: str) -> tuple[bytes, list[str]]:
    """Fill ${NAME} / ${NAME:-default} outside comments from the environment.
    Returns the seed and the names that are unset and have no default (never
    their values)."""
    missing: list[str] = []

    def value(match: re.Match) -> str:
        name, default = match.group(1), match.group(2)
        found = os.environ.get(name, "")
        if not found and default is None:
            missing.append(name)
        found = found or (default or "")
        return found.replace("\\", "\\\\").replace('"', '\\"')

    lines = [line if line.lstrip().startswith("#") else PLACEHOLDER.sub(value, line)
             for line in template.splitlines(keepends=True)]
    return "".join(lines).encode(), sorted(set(missing))


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("--daemon-binary", type=Path, help="linux daemon binary to mount into --image")
    parser.add_argument("--image", default="python:3.13-slim",
                        help="container image; must provide python3 and CA certificates (and daemon, without --daemon-binary)")
    seeds = parser.add_mutually_exclusive_group(required=True)
    seeds.add_argument("--seed-template", type=Path, help="template with ${NAME} placeholders filled from the environment")
    seeds.add_argument("--seed", type=Path, help="finished agent.toml with real keys")
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--prefix", default=f"aico-config-web-live-{os.getpid()}")
    parser.add_argument("--tts-provider", default="alicloud", help="TTS record used for the loopback")
    parser.add_argument("--groups", default="model,voice,mode,common,backup")
    args = parser.parse_args()

    source = args.seed_template or args.seed
    if not source.is_file():
        print(f"seed configuration not found: {source}", file=sys.stderr)
        return 2
    if args.seed_template:
        seed, missing = render_seed(source.read_text(encoding="utf-8"))
        if missing:
            print("missing secrets or variables for the seed: " + ", ".join(missing), file=sys.stderr)
            return 2
    else:
        seed = source.read_bytes()
    binary = str(args.daemon_binary.resolve()) if args.daemon_binary else ""
    if binary and not Path(binary).is_file():
        print(f"daemon binary not found: {binary}", file=sys.stderr)
        return 2
    factory = (REPO / "docker" / "dev" / "agent.toml").read_bytes()
    groups = set(args.groups.split(","))
    args.out.mkdir(parents=True, exist_ok=True)
    # Scrub every saved credential plus the exact secret values the template
    # was filled with, whatever their length or field name.
    filled = {os.environ[n].encode() for n in placeholder_names(source) if args.seed_template
              and SECRET_NAME.search(n) and len(os.environ.get(n, "")) >= MIN_SECRET_LEN}
    rec = Results(KNOWN_ISSUES, preflight.CASE_NEEDS, secrets_in(seed) | filled)
    setup_failed = False
    started = time.time()
    containers: list[Container] = []

    def guarded(group: str, fn, *fn_args) -> None:
        try:
            fn(*fn_args)
        except Exception:  # one broken group must not hide the others
            rec.error(group, traceback.format_exc(limit=3))

    try:
        if groups & {"model", "voice", "mode", "common"}:
            pc = Container(f"{args.prefix}-pc", args.image, "container", seed, binary=binary)
            containers.append(pc)
            pc.start()
            guarded("preflight", preflight.run, pc, rec)
            # Each group starts from the seed, so a group that stops half-way
            # cannot make the next one fail.
            plan = [("model", "A", pc_cases.run_model_cases, (pc, rec)),
                    ("voice", "B", voice.run_cases, (pc, rec, args.tts_provider, "今天天气很好，我们去公园散步吧。", "天气")),
                    ("mode", "C", pc_cases.run_mode_cases, (pc, rec)),
                    ("common", "E", pc_cases.run_common_cases, (pc, rec, seed))]
            for group, label, fn, fn_args in plan:
                if group in groups:
                    pc_cases.restore_file(pc, seed)
                    guarded(label, fn, *fn_args)
        if "backup" in groups:
            a = Container(f"{args.prefix}-board-a", args.image, "board", seed, binary=binary)
            b = Container(f"{args.prefix}-board-b", args.image, "board", factory, binary=binary)
            containers += [a, b]
            a.start()
            b.start()
            guarded("D", backup_cases.run_cases, a, b, rec, pc_cases.ALT_MODEL)
    except Exception as exc:
        setup_failed = True
        rec.error("setup", traceback.format_exc(limit=3), getattr(exc, "logs", ""))
    finally:
        # Agent logs are not kept: they may carry provider responses, and the
        # artifacts of this public repository are world-readable.
        for c in containers:
            c.remove()

    elapsed = time.time() - started
    (args.out / "results.json").write_text(json.dumps(rec.rows, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    summary = summary_text(rec, elapsed)
    (args.out / "summary.txt").write_text(summary, encoding="utf-8")
    print(summary, end="")
    annotate(summary)
    (args.out / "key_problems.json").write_text(json.dumps(rec.bad_keys, ensure_ascii=False) + "\n", encoding="utf-8")
    if setup_failed or not rec.rows:
        return 2
    if rec.failed():
        return 1
    return 3 if rec.bad_keys else 0


if __name__ == "__main__":
    sys.exit(main())
