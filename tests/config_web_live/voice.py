"""Off-board STT/TTS checks (group B).

STT: a fixed WAV goes through the saved STT provider and must transcribe; the
same audio with a wrong credential must fail, which proves the check reached
the provider.

TTS: the Agent plays synthesized audio through audio_service, which a PC
container lacks. A fake audio_service (fake_audio_service.py) on the default
socket saves the PCM instead, and the saved STT provider must transcribe it
back to the input text.
"""

from __future__ import annotations

import base64
import time

from common import HERE, Container, Results, first_detail, rejected_for_auth, run

BAD = "invalid-test-secret-0000"
SOCKET = "/run/audio_service/audio_service.sock"
CAPTURE = "/tmp/tts_capture"


def wrong_credentials(kind: str, provider: str) -> dict:
    values = {"provider": provider}
    if kind == "tencent-asr":
        values.update(secret_id=BAD, secret_key=BAD)
    else:
        values["api_key"] = BAD
    return values


def audio_socket_present(c: Container) -> bool:
    return run("docker", "exec", c.name, "test", "-S", SOCKET).returncode == 0


def start_fake_audio(c: Container) -> bool:
    run("docker", "cp", str(HERE / "fake_audio_service.py"), f"{c.name}:/tmp/fake_audio_service.py", check=True)
    run("docker", "exec", "-d", c.name, "python3", "/tmp/fake_audio_service.py", SOCKET, CAPTURE, check=True)
    for _ in range(20):
        if run("docker", "exec", c.name, "test", "-S", SOCKET).returncode == 0:
            return True
        time.sleep(0.5)
    return False


def stop_fake_audio(c: Container) -> None:
    script = ('for p in /proc/[0-9]*; do case "$(tr "\\0" " " < $p/cmdline 2>/dev/null)" in '
              'python3*fake_audio_service.py*) kill "${p#/proc/}";; esac; done; '
              f'rm -rf /run/audio_service {CAPTURE} /tmp/fake_audio_service.py')
    run("docker", "exec", c.name, "sh", "-c", script)


def latest_capture(c: Container) -> bytes:
    path = run("docker", "exec", c.name, "sh", "-c", f"ls -t {CAPTURE}/*.wav 2>/dev/null | head -1").stdout.decode().strip()
    return run("docker", "exec", c.name, "cat", path).stdout if path else b""


def run_cases(c: Container, rec: Results, tts_provider: str, text: str, expect: str) -> None:
    cfg = c.config()
    stt = (cfg.get("stt") or {}).get("provider") or ""
    kind = ((cfg.get("stt_providers") or {}).get(stt) or {}).get("type") or stt
    audio = base64.b64encode((HERE / "fixtures" / "stt_weather_zh.wav").read_bytes()).decode()

    # The key preflight already transcribed this recording with the saved key.
    d = rec.probes.get("stt") or c.provider_test("stt", {"provider": stt}, audio_base64=audio)
    transcript = d.get("transcript") or ""
    rec.record("B-02", "P0", f"STT with audio -> transcript ({stt})", d.get("ok") is True and expect in transcript,
               f"transcript={transcript!r} {'' if d.get('ok') else first_detail(d)}")

    d = c.config_test("stt", wrong_credentials(kind, stt), audio_base64=audio)
    rec.record("B-02b", "P0", "STT wrong credential is rejected", rejected_for_auth(d), first_detail(d))

    if audio_socket_present(c):
        # Never replace (or clean up) a real audio service.
        rec.record("B-03", "P0", f"TTS synthesize ({tts_provider})", False, f"{SOCKET} already exists; refusing to replace it")
        return
    try:
        if not start_fake_audio(c):
            rec.record("B-03", "P0", f"TTS synthesize ({tts_provider})", False, "fake audio_service did not start")
            return
        d = c.provider_test("tts", {"provider": tts_provider}, text=text)
        rec.key_check("tts", d, tts_provider)
        wav = latest_capture(c)
        rec.record("B-03", "P0", f"TTS synthesize ({tts_provider}, fake audio_service)", d.get("ok") is True and len(wav) > 44,
                   f"ok={d.get('ok')} pcm_bytes={max(len(wav) - 44, 0)} {'' if d.get('ok') else first_detail(d)}")
        if len(wav) > 44:
            back = c.provider_test("stt", {"provider": stt}, audio_base64=base64.b64encode(wav).decode())
            heard = back.get("transcript") or ""
            rec.record("B-04x", "P0", "TTS -> STT loopback matches the text", expect in heard, f"transcript={heard!r}")
        else:
            rec.record("B-04x", "P0", "TTS -> STT loopback matches the text", False, "no TTS audio captured")

        d = c.config_test("tts", {"provider": tts_provider, "api_key": BAD}, text="测试")
        rec.record("B-05", "P0", "TTS wrong key is rejected", rejected_for_auth(d),
                   first_detail(d) + (" (the saved record key overrides the submitted key)" if d.get("ok") else ""))
    finally:
        stop_fake_audio(c)
