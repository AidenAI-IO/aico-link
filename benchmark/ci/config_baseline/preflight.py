"""Key preflight: one request per saved credential before the cases run.

A case that needs a credential the preflight found unusable (rejected, expired,
out of credit) is reported as KEY instead of FAIL, so an expired key on the
runner is not mistaken for a regression in the pull request.
"""

from __future__ import annotations

import base64

import voice
from common import HERE, Container, Results


def first_detail(body: dict) -> str:
    """The provider's error in full (the case tables shorten it)."""
    parts = [str(r.get("detail") or "") for r in body.get("results") or [] if not r.get("passed")]
    return " | ".join(parts or [str(body.get("error") or "")])[:400]


# Case -> saved credentials it calls a provider with.
CASE_NEEDS: dict[str, tuple[str, ...]] = {
    "A-02": ("model",), "A-06": ("model",), "A-07": ("model",), "A-14": ("decision",),
    "B-02": ("stt",), "B-03": ("tts",), "B-04x": ("tts", "stt"),
    "D-03": ("model",), "D-04": ("model",),
}


def run(c: Container, rec: Results, tts_provider: str) -> None:
    cfg = c.config()

    model = cfg.get("model") or {}
    _, body, _ = c.api("POST", "/api/config/test", {"section": "model", "values": {"provider": model.get("provider"), "model": model.get("model")}})
    rec.key_check("model", body.get("ok") is True, f"{model.get('provider')}: {first_detail(body)}")

    decision = cfg.get("decision") or {}
    if decision.get("provider"):
        _, body, _ = c.api("POST", "/api/config/test", {"section": "decision", "values": {"provider": decision.get("provider"), "model": decision.get("model")}})
        rec.key_check("decision", body.get("ok") is True, f"{decision.get('provider')}: {first_detail(body)}")

    stt = (cfg.get("stt") or {}).get("provider") or ""
    audio = base64.b64encode((HERE / "fixtures" / "stt_weather_zh.wav").read_bytes()).decode()
    body = c.config_test("stt", {"provider": stt}, audio_base64=audio)
    rec.key_check("stt", body.get("ok") is True, f"{stt}: {first_detail(body)}")

    # TTS plays its audio, so it needs the fake audio service like case B-03.
    if voice.start_fake_audio(c):
        try:
            body = c.config_test("tts", {"provider": tts_provider}, text="预检")
        finally:
            voice.stop_fake_audio(c)
        rec.key_check("tts", body.get("ok") is True, f"{tts_provider}: {first_detail(body)}")
