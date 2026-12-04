"""Configuration backup import/export cases (group D) without a board.

Two board-profile containers stand in for two boards:
  A starts from the seed configuration (real keys);
  B starts from the factory default (docker/dev/agent.toml).
"""

from __future__ import annotations

import re
import tomllib

from common import Container, Results, js, secrets_in


def export(c: Container):
    return c.http("GET", "/api/config/backup")


def model_test(c: Container):
    model = c.config().get("model") or {}
    result = c.provider_test("model", {"provider": model.get("provider"), "model": model.get("model")})
    return result.get("ok"), model


def other_model(c: Container, provider: str, current: str, fallback: str) -> str:
    """A model of the same provider that differs from the current one."""
    models = c.api("GET", f"/api/models?provider={provider}&record={provider}")[1].get("models") or []
    ids = [m.get("id") for m in models if m.get("id")] + [fallback]
    return next((i for i in ids if i != current), "")


def run_cases(a: Container, b: Container, rec: Results, alt_model: str) -> None:
    secrets = secrets_in(a.file())

    status, headers, body = export(a)
    disposition = headers.get("Content-Disposition", "")
    try:
        parsed = tomllib.loads(body.decode())
        grouped = bool(parsed) and all(k.endswith("_settings") for k in parsed)
    except (tomllib.TOMLDecodeError, UnicodeDecodeError):
        parsed, grouped = {}, False
    keys_in = sum(1 for s in secrets if s in body)
    filename = re.findall(r'filename="([^"]+)', disposition)
    rec.record("D-01", "P0", "export backup", status == 200 and "application/toml" in headers.get("Content-Type", "")
               and bool(re.search(r"aico-config-\d{8}-\d{6}\.toml", disposition)) and grouped,
               f"http={status} file={filename} tables={sorted(parsed)[:6]}")
    exported = body

    status, _, _ = a.http("PUT", "/api/config/backup", raw_body=exported)
    state, app = a.wait_applied()
    again = export(a)[2]
    rec.record("D-02", "P0", "re-import an unchanged backup", status == 200 and again == exported and state in ("applied", "reboot_required"),
               f"http={status} state={state} reasons={app.get('reboot_reasons') or app.get('apply_reasons') or []} identical={again == exported}")

    original = a.config().get("model") or {}
    alt_model = other_model(a, str(original.get("provider")), str(original.get("model")), alt_model)
    changed = re.sub(rb'(?m)^(\[model_settings\.model\][^\[]*?^model = )"[^"]*"', rb'\1"' + alt_model.encode() + rb'"', exported, count=1)
    status, _, _ = a.http("PUT", "/api/config/backup", raw_body=changed)
    state, _ = a.wait_applied()
    ok, model = model_test(a)
    rec.record("D-03", "P0", "import a changed backup",
               bool(alt_model) and changed != exported and status == 200 and state in ("applied", "reboot_required")
               and model.get("model") == alt_model and ok is True,
               f"http={status} state={state} model {original.get('model')} -> {model.get('model')} (wanted {alt_model or 'none available'}) "
               f"model_test_ok={ok}")
    a.http("PUT", "/api/config/backup", raw_body=exported)
    a.wait_applied()

    before_b = b.config().get("model") or {}
    status, _, _ = b.http("PUT", "/api/config/backup", raw_body=exported)
    state, _ = b.wait_applied()
    ca, cb = a.config(), b.config()
    sections = ("model", "model_providers", "voice_model", "voice_model_providers", "stt", "stt_providers", "tts", "tts_providers", "decision")
    same = all(ca.get(k) == cb.get(k) for k in sections)
    ok, model = model_test(b)
    rec.record("D-04", "P0", "migrate board A -> board B", status == 200 and state in ("applied", "reboot_required") and same and ok is True,
               f"http={status} state={state} B_before={before_b.get('provider')}/{before_b.get('model')} "
               f"after={model.get('provider')}/{model.get('model')} sections_equal={same} B_model_test_ok={ok}")

    def rejected(case_id, priority, name, payload, want_status, want_text):
        before = export(a)[2]
        status, _, raw = a.http("PUT", "/api/config/backup", raw_body=payload)
        error = js(raw).get("error") or raw.decode(errors="replace")[:120]
        unchanged = export(a)[2] == before
        rec.record(case_id, priority, name, status == want_status and want_text in str(error) and unchanged,
                   f"http={status} unchanged={unchanged} error={str(error)[:110]}")

    # Empty, malformed, legacy flat and dangling-reference imports (D-05 to
    # D-08) are format validation that the Go tests cover
    # (TestConfigBackupImportRejects*); the size limit is only checked here.
    rejected("D-09", "P1", "reject an oversized file (>1 MiB)", exported + b"\n# " + b"x" * (1024 * 1024) + b"\n", 413, "too large")

    rec.record("D-10", "P1", "export carries the saved secrets", keys_in == len(secrets) and bool(secrets),
               f"export contains {keys_in}/{len(secrets)} saved secrets (a backup must restore working keys; "
               "the LAN login that protects it can only be checked on a board)")
