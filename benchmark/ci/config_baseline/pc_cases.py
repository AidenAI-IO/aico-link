"""Model (A), realtime/mode (C) and common rule (E) cases on the PC profile.

The seed configuration must contain a `deepseek` model record with a key and
use it for the main model; see README.md. Each case restores what it changed.
"""

from __future__ import annotations

import hashlib
import json
import re
import time

from common import Container, Results, first_detail, run, secrets_in, tar_file

BAD = "sk-invalid-test-key-0000"
PROVIDER, MODEL, ALT_MODEL = "deepseek", "deepseek-flash", "deepseek-v4-pro"


def tables(text: str, skip: tuple[str, ...]) -> dict[str, str]:
    out, current, name = {}, [], None
    for line in text.splitlines():
        match = re.match(r"^\[([^\[\]]+)\]", line)
        if match:
            out[name] = "\n".join(current)
            current, name = [], match.group(1)
        elif line.strip() and not line.strip().startswith("#"):
            current.append(line.strip())
    out[name] = "\n".join(current)
    return {k: v for k, v in out.items() if k and not k.startswith(skip)}


def run_model_cases(c: Container, rec: Results) -> None:
    secrets = secrets_in(c.file())
    start = c.config()
    model0 = dict(start.get("model") or {})
    restore = {"model": {"provider": model0.get("provider"), "model": model0.get("model")}}

    s, b, _ = c.patch({"model": {"provider": PROVIDER, "model": ALT_MODEL}})
    state, _ = c.wait_applied()
    now = c.config().get("model") or {}
    rec.record("A-01", "P0", "save main model", s == 200 and b.get("persisted") and now.get("model") == ALT_MODEL and state == "applied",
               f"http={s} persisted={b.get('persisted')} apply={b.get('apply')} state={state} model={now.get('model')}")
    c.patch(restore)
    c.wait_applied()

    s, b, _ = c.api("POST", "/api/config/test", {"section": "model", "values": {"provider": PROVIDER, "model": MODEL}})
    rec.record("A-02", "P0", "model test, saved key", s == 200 and b.get("ok") is True, f"http={s} {first_detail(b)}")

    s, b, _ = c.api("POST", "/api/config/test", {"section": "model", "values": {"provider": PROVIDER, "model": MODEL, "api_key": BAD}})
    rec.record("A-03", "P0", "model test, wrong key must fail", b.get("ok") is False, f"http={s} {first_detail(b)}")

    s, b, _ = c.api("POST", "/api/config/test", {"section": "model", "values": {}})
    rec.record("A-04", "P0", "model test, missing values", s < 500 and b.get("ok") is False and "model" in json.dumps(b),
               f"http={s} {first_detail(b)}")

    leaks = []
    for path in ("/api/config", "/api/config/schema", f"/api/models?provider={PROVIDER}&record={PROVIDER}", "/api/config/application"):
        raw = c.http("GET", path)[2]
        leaks += [path for secret in secrets if secret in raw]
    rec.record("A-05", "P0", "API keys never returned", not leaks and bool(secrets),
               f"checked {len(secrets)} saved secrets across 4 endpoints; leaks={sorted(set(leaks)) or 'none'}")

    s, _, _ = c.patch({"model_providers": {PROVIDER: {"type": PROVIDER}}})
    c.wait_applied()
    has = ((c.config().get("model_providers") or {}).get(PROVIDER) or {}).get("has_api_key")
    _, b2, _ = c.api("POST", "/api/config/test", {"section": "model", "values": {"provider": PROVIDER, "model": MODEL}})
    rec.record("A-06", "P0", "save record without key keeps key", has is True and b2.get("ok") is True,
               f"patch http={s} has_api_key={has} test_ok={b2.get('ok')}")

    s, b, _ = c.api("GET", f"/api/models?provider={PROVIDER}&record={PROVIDER}&locale=zh-CN")
    ids = [m.get("id") for m in b.get("models") or []]
    rec.record("A-07", "P0", "live model catalog", b.get("source") == "provider" and MODEL in ids, f"source={b.get('source')} models={ids}")

    out = []
    for provider, key, want in (("kimi", None, "missing_key"), (PROVIDER, BAD, "auth_failed"), ("nosuch", None, "manual")):
        if key:
            d = c.api("POST", "/api/models", {"provider": provider, "api_key": key})[1]
        else:
            d = c.api("GET", f"/api/models?provider={provider}")[1]
        out.append((provider, d.get("status"), want))
    d = c.api("POST", "/api/models", {"provider": "ollama", "base_url": "http://127.0.0.1:9"})[1]
    out.append(("ollama-down", d.get("status"), "unavailable"))
    rec.record("A-08", "P1", "catalog error statuses", all(g == w for _, g, w in out), " ".join(f"{p}:{g}" for p, g, _ in out))

    d = c.api("GET", "/api/models?provider=openrouter")[1]
    rec.record("A-09", "P1", "OpenRouter public list", d.get("source") == "provider" and len(d.get("models") or []) > 50,
               f"source={d.get('source')} count={len(d.get('models') or [])} {d.get('error') or ''}")

    s, _, _ = c.patch({"model": {"model": "manual-test-model-id"}})
    c.wait_applied()
    got = (c.config().get("model") or {}).get("model")
    rec.record("A-10", "P1", "manual model ID", s == 200 and got == "manual-test-model-id", f"http={s} model={got}")
    c.patch(restore)
    c.wait_applied()

    s, b, _ = c.api("POST", "/api/models", {"provider": "openai", "api_key": "x", "base_url": "http://example.com"})
    rec.record("A-11", "P1", "draft base_url only for Ollama", s == 400, f"http={s} {b.get('error')}")

    # A failing backend deletes the in-use record; put the saved file back.
    before_delete = c.file()
    s, b, _ = c.patch({"model_providers": {PROVIDER: None}})
    still = PROVIDER in (c.config().get("model_providers") or {})
    rec.record("A-12", "P1", "cannot delete the in-use provider", s >= 400 and still, f"http={s} still_present={still} {str(b.get('error') or '')[:90]}")
    if not still:
        restore_file(c, before_delete)

    decision = start.get("decision") or {}
    s, b, _ = c.api("POST", "/api/config/test", {"section": "decision", "values": {"provider": decision.get("provider"), "model": decision.get("model")}})
    rec.record("A-14", "P2", "decision model test", b.get("ok") is True, f"http={s} {first_detail(b)}")


def restore_file(c: Container, data: bytes) -> None:
    """Write agent.toml back; the throwaway container needs no Agent reload."""
    run("docker", "cp", "-", f"{c.name}:/userdata/agent/", input=tar_file("agent.toml", data), check=True)
    c.wait_applied()


def run_mode_cases(c: Container, rec: Results) -> None:
    _, d, _ = c.api("GET", "/api/device/status")
    flag = (d.get("agent_status") or {}).get("classic_voice_enabled")
    rec.record("B-10", "P1", "PC reports Classic voice disabled", flag is False, f"classic_voice_enabled={flag}")

    before = c.config()
    mode0 = (before.get("agent") or {}).get("input_mode")
    rt0 = (before.get("voice_model") or {}).get("provider")
    s, _, _ = c.patch({"agent": {"input_mode": "realtime"}, "voice_model": {"provider": "qwen"}})
    st, _ = c.wait_applied()
    now = c.config()
    rec.record("C-01", "P0", "enable realtime (qwen)",
               (now.get("agent") or {}).get("input_mode") == "realtime" and (now.get("voice_model") or {}).get("provider") == "qwen",
               f"http={s} state={st} input_mode={(now.get('agent') or {}).get('input_mode')} provider={(now.get('voice_model') or {}).get('provider')}")

    c.patch({"voice_model_providers": {"nokey-test": {"type": "qwen"}}})
    c.wait_applied()
    s, b, _ = c.patch({"voice_model": {"provider": "nokey-test"}})
    current = (c.config().get("voice_model") or {}).get("provider")
    rec.record("C-02", "P0", "realtime refuses a provider without key", s >= 400 or current != "nokey-test",
               f"http={s} provider_now={current} {str(b.get('error') or '')[:90]}")
    c.patch({"voice_model": {"provider": "qwen"}})
    c.wait_applied()
    c.patch({"voice_model_providers": {"nokey-test": None}})
    c.wait_applied()

    modes = []
    for mode in ("stt", "realtime", "stt"):
        s, _, _ = c.patch({"agent": {"input_mode": mode}})
        c.wait_applied()
        modes.append(((c.config().get("agent") or {}).get("input_mode"), s))
    after = c.config()
    kept = after.get("stt_providers") == before.get("stt_providers") and \
        (after.get("voice_model_providers") or {}) == (before.get("voice_model_providers") or {})
    rec.record("C-04", "P0", "switch modes, providers kept", [m[0] for m in modes] == ["stt", "realtime", "stt"] and kept,
               f"modes={modes} providers_kept={kept}")
    c.patch({"agent": {"input_mode": mode0}, "voice_model": {"provider": rt0}})
    c.wait_applied()


def run_common_cases(c: Container, rec: Results, seed: bytes) -> None:
    start = c.config()
    model0 = dict(start.get("model") or {})

    def digest() -> str:
        return hashlib.sha256(c.file()).hexdigest()

    h0 = digest()
    s, b, _ = c.api("POST", "/api/config/plan", {"config": {"model": {"model": ALT_MODEL}}})
    unchanged = digest() == h0
    rec.record("E-01", "P0", "plan validates without saving", s == 200 and b.get("ok") and unchanged,
               f"http={s} apply={b.get('apply')} changed={b.get('changed_paths')} file_unchanged={unchanged}")

    c.patch({"model": {"model": ALT_MODEL}})
    t0 = time.time()
    st, body = c.wait_applied()
    rec.record("E-02", "P0", "application reaches applied", st == "applied",
               f"state={st} after {time.time() - t0:.1f}s {str(body.get('error') or '')[:160]}")
    c.patch({"model": {"provider": model0.get("provider"), "model": model0.get("model")}})
    c.wait_applied()

    locale0 = (start.get("agent") or {}).get("locale") or "zh-CN"
    s, _, _ = c.api("PUT", "/api/config/locale", {"locale": "en-US"})
    s2, _, _ = c.api("PUT", "/api/config/locale", {"locale": locale0 if locale0 in ("zh-CN", "en-US") else "zh-CN"})
    rec.record("E-04", "P1", "change UI language and back", s == 200 and s2 == 200, f"set en-US http={s}, back http={s2}")

    skip = ("model_settings", "voice_settings", "basic_settings.language")
    a, b_ = tables(seed.decode(), skip), tables(c.file().decode(), skip)
    diff = sorted(k for k in set(a) | set(b_) if a.get(k) != b_.get(k))
    rec.record("E-05", "P1", "other sections untouched", not diff, f"changed non-model/voice tables: {diff or 'none'}")
