"""Key preflight: one request per saved credential before the cases run.

A case that needs a credential the preflight found unusable (rejected, expired,
out of credit) is reported as KEY instead of FAIL, so an expired key in the
CI secrets is not mistaken for a regression. The responses double as cases
A-02, A-14 and B-02, so no provider is called twice for the same check. TTS is
checked by case B-03 itself (it needs the fake audio service).
"""

from __future__ import annotations

import base64

from common import HERE, Container, Results

# Case -> saved credentials it calls a provider with.
CASE_NEEDS: dict[str, tuple[str, ...]] = {
    "A-02": ("model",), "A-06": ("model",), "A-07": ("model",), "A-14": ("decision",),
    "B-02": ("stt",), "B-03": ("tts",), "B-04x": ("tts", "stt"),
    "D-03": ("model",), "D-04": ("model",),
}

# Credential name -> the CI secrets to update when it is unusable.
KEY_SECRETS: dict[str, str] = {
    "model": "CONFIG_WEB_DEEPSEEK_API_KEY",
    "decision": "CONFIG_WEB_GEMINI_API_KEY",
    "stt": "CONFIG_WEB_TENCENT_ASR_SECRET_ID / CONFIG_WEB_TENCENT_ASR_SECRET_KEY",
    "tts": "CONFIG_WEB_ALICLOUD_API_KEY",
}


def run(c: Container, rec: Results) -> None:
    cfg = c.config()

    model = cfg.get("model") or {}
    result = c.provider_test("model", {"provider": model.get("provider"), "model": model.get("model")})
    rec.key_check("model", result, str(model.get("provider")))

    decision = cfg.get("decision") or {}
    if decision.get("provider"):
        result = c.provider_test("decision", {"provider": decision.get("provider"), "model": decision.get("model")})
        rec.key_check("decision", result, str(decision.get("provider")))

    stt = (cfg.get("stt") or {}).get("provider") or ""
    audio = base64.b64encode((HERE / "fixtures" / "stt_weather_zh.wav").read_bytes()).decode()
    rec.key_check("stt", c.provider_test("stt", {"provider": stt}, audio_base64=audio), stt)
