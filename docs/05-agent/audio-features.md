---
sidebar_position: 5
---

# Voice Capabilities: VAD / STT / TTS

The Go Agent supports device-side voice interaction, primarily consisting of `internal/agent/audio_client.go`, `audio_dialog.go`, `vad.go`, `stt.go`, and the `tts/` provider.

## Architecture

```text
┌─────────────┐
│   daemon    │
└──────┬──────┘
       ├─────────────────────────► HTTP Server / Web UI (all input modes)
       │
       ├─ input_mode=stt ────────► Classic continuous voice session
       │                            (Silero VAD, optional Smart Turn, STT/LLM/TTS)
       └─ input_mode=realtime ───► Realtime Voice Session
```

## Components

| Component | Files | Description |
| --- | --- | --- |
| Audio client | `audio_client.go` | Connects to `audio_service`, starts recording/playback sessions, reads/writes PCM chunks |
| VAD | `vad.go` + `/usr/lib/aico/rknn_vad` or `/usr/lib/aico/cpu_vad` | Silero VAD speech activity; input is fixed at 16 kHz, 512 samples/32 ms, with `state` maintained in helper |
| Smart Turn | `turn_detect.go` + `/usr/lib/aico/smart_turn_helper` | Opt-in on-device turn-complete probability; enabled only when Classic `turn_detection_*` paths are set. Otherwise Silero uses silence-only endpointing |
| STT | `stt.go`, provider-specific clients | OpenAI Whisper, OpenRouter, Tencent Cloud ASR, Qwen ASR, Google Cloud STT, and optional local [TinyASR](../../tinyasr/README.md); `tencent` / `tencent_asr` remain compatibility aliases for `tencent-asr` |
| TTS | `tts/`, `tts_helpers.go` | Pluggable TTS provider, outputs PCM for the configured playback backend; automatically resamples to the target playback sample rate when necessary |
| Dialog manager | `audio_dialog.go` | Orchestrates continuous-mic session recording, VAD (optional Smart Turn), STT rotate, LLM/TTS, and barge-in |
| Voice notifications | `voice_notification.go`, `tts_fallback.go` | Adds a persistent response tail or final-turn failure replacement before TTS, with bundled local WAV fallback when final TTS is unavailable |

## Board model lifetime

Classic loads TinyASR only when the **selected** STT provider is `tinyasr`.
With cloud STT, the Agent uses standalone Silero, even if a local provider
record and its weights are installed. A successful switch from TinyASR to
cloud STT stops the combined worker and releases its model memory.

With the default Silero executables, Classic `tinyasr` preloads **one**
[separately installed worker](../../tinyasr/README.md) for both VAD and
Simplified Chinese recognition. It decodes confirmed speech as it arrives,
but returns only final text after speaker admission. Listening batches two
32 ms frames; barge-in still checks every frame. Keep both Smart Turn paths
empty for `silence_ms` endpointing (default 550 ms). A custom VAD executable
keeps the separate VAD and one-shot ASR path. The worker stays loaded between
sessions; stop the debugger and disable UI Grounding before using resident
RKNN on the 100 MiB CMA board.

Classic (`stt`) preloads the selected Silero VAD backend. Smart Turn preloads
after VAD if either `turn_detection_model_path` or `turn_detection_helper_path`
is set. A missing path uses its default. Switching to Realtime releases both
Classic helpers. Changing detection thresholds or silence timings reuses the
existing helpers when their model and executable paths still match. The split
RKNN VAD reinitializes its encoder when resetting after inference to avoid a
driver hang. Resets before any frames arrive leave the preloaded encoder intact.

With Classic enabled, `voice_speaker_gate_enabled = true` and an enrolled owner,
the packaged ERes2Net helpers keep their RKNN context and CPU projection weights
loaded. Disabling the gate, removing the owner, or leaving Classic releases the
helpers after in-flight use. Agent shutdown interrupts in-flight inference and
reaps the helpers. Enrollment can also run on demand. Upload and
microphone enrollment share one slot. If an enrollment is already pending or
running, the next request receives HTTP 409 and can retry. Canceling a request
while it waits for the model frees the slot. If the resident helpers fail to
start, verification uses the file-based helpers and retries residency after a
short delay. Custom speaker tool directories use the file-based interface.

## Input Modes

### `input_mode = "stt"`

Runs the Classic continuous voice session alongside the HTTP server and Web UI
(Realtime-like shell, local STT/LLM/TTS pipeline):

1. Wakeup opens a session and keeps the microphone open for the whole session;
2. Silero VAD detects speech and ends the turn on silence; when Classic Smart Turn paths are configured, short silence asks Smart Turn whether the turn is complete (long silence force-commits);
3. Streaming STT is finalized and rotated at each turn boundary without closing the mic;
4. STT text goes to Agent runtime;
5. TTS synthesizes the reply while the mic stays open for barge-in;
6. Session ends on listen timeout, max turns, an idle listen-button press, a successful `wait_for_wakeup` after goodbye/standby intent, or process stop. A spoken farewell without that tool call does not end the session.

Classic plays the same rising ready tone as Realtime when recording starts,
without a connecting pulse.

In Realtime voice mode, connections that take less than 500 ms play only the
rising ready tone. If Wi-Fi recovery or provider setup takes longer, a soft
pulse starts after 500 ms and repeats every 1.33 seconds on the selected
speaker. It stops when the session is ready or 15 seconds after wakeup,
whichever comes first. This limit silences only the pulse: a later successful
connection still plays the ready tone.

The device starts microphone capture after the ready tone.
A browser can buffer microphone audio while connecting. If the capture
formats match, the session keeps up to the most recent 10 seconds of audio.

Cancelling or failing to connect stops the pulse without a ready tone.
Provider reconnections within the same conversation do not replay either cue.
The pulse is adapted
from [FunnyDude's 5 Blip UI](https://opengameart.org/content/5-blip-ui-sound-effects)
and the ready tone from [Kenney's Interface Sounds](https://opengameart.org/content/interface-sounds).
Both sources are [CC0](https://creativecommons.org/publicdomain/zero/1.0/).

Continuous Classic and Realtime voice conversations play a short falling tone
on the session speaker when they return to standby normally. Speaker mute
silences the cue. Individual turns, interruptions, provider reconnections and
text-only sessions do not trigger it.

#### Web UI voice mode

The Agent Web UI offers the same voice button in Classic mode as in realtime
mode (see [Audio routes and the Web UI voice mode](realtime-voice.md#audio-routes-and-the-web-ui-voice-mode)).
Pressing it opens a Classic session that captures and plays audio in that
browser over `/api/realtime/voice/ws`, using HTTPS as described in
[HTTPS for browser audio](realtime-voice.md#https-for-browser-audio). The
STT, VAD, Agent, and TTS pipeline is unchanged; only the audio endpoint
differs. A session the board started shows the same orb, mute toggles, and
End button, with audio on the device.

- A browser session ignores the listen timeouts and `voice_max_turns`; it
  lasts until End, until the browser disconnects, or until a configuration
  reload. `wait_for_wakeup` still ends it.
- A wake word or double-tap on the device button during a browser session is ignored, so it
  cannot cut the reply short or open the board microphone.
- Muting the microphone feeds silence to VAD and STT; muting the speaker
  plays silence in place of replies, prompt tones included. Both apply on
  either route.
- While a browser session runs, the spoken reply to a message typed in the
  composer also plays in that browser.

Typed `/api/chat` messages are text only in Classic mode: they never open
the microphone, and outside a voice session they play no prompt tone and no
spoken reply (including tool-call speech and the spoken replacement for a
failed turn). During a voice session a typed message joins the conversation,
so its reply is spoken on that session's route: the device speaker, or the
browser that started it. To open a session, say the wake word, double-tap
the device button, or use the Web UI voice button.

For temporary device-speaker testing, start the Agent with
`AICO_TEXT_CHAT_TTS=1`. Typed chats then use the configured standalone TTS for
streamed speech, tool progress, and final replies without opening a microphone.
An active voice session keeps its existing route and speaker mute behavior.
Remove the variable and restart the Agent to restore silent text chat. A
systemd drop-in under `/run/systemd/system/aico-agent.service.d/` can enable
this override only until the next device reboot.

The legacy single-turn mode (`voice_followup_enabled = false`) does not offer
the Web UI voice button.

Before final non-streaming TTS, the runtime passes the spoken reply through the shared [Voice Notification manager](voice-notifications.md). A successful turn may receive one short persistent tail. A final LLM failure may use a fixed replacement. These changes affect spoken text only, not assistant history or UI response text.

### `input_mode = "realtime"`

Runs the realtime voice session selected by `[voice_settings.realtime].provider` from the
named `[voice_settings.realtime.providers]` records. Realtime activation is selected
explicitly by `input_mode = "realtime"`; it is not controlled by API key
presence. The realtime session also supports `/api/chat` activation when the
hardware wakeup button is unavailable.

See [Realtime Voice Module](realtime-voice.md) for the adapter layers,
provider capability differences, and event lifecycle.

## Wakeup Trigger

Double-tap the device button to open a Classic voice session. On current boards the MCU reports a `touch_key` wakeup event to the Agent; the MCU's ASR wakeup event uses the same voice flow. Prefer the MCU event service for this path. `tap_wakeup_enabled` and `keyword_wakeup_enabled` independently control double-tap wakeup and keyword wakeup. Both default to `true`. In Classic STT mode, wakeup opens a continuous voice session (`voice_followup_enabled` defaults to `true`); set it to `false` only when you need the legacy one-utterance-per-wakeup path. After wakeup, the mic stays open for follow-up turns within `voice_followup_timeout_ms`; `voice_first_turn_timeout_ms` controls the first-turn waiting window, and `voice_max_turns` controls the maximum number of turns per session. Silero detects barge-in speech during thinking and TTS playback so near-field talk can force-stop output; `voice_interrupt_on_wakeup` still controls whether another wakeup cancels the active turn. During Classic listen, a button press while speech is in progress ends the utterance early; a button press while idle listening (no speech yet) closes the session and returns to wakeup-waiting. Duplicate wakeups already drained for the current listen are ignored.

On Aico Link SCH v1, wakeup depends on the MCU service: GPIO 33/32 drive RK628 power/reset, so the daemon never falls back to GPIO wakeup when the MCU socket is missing.

Classic STT Agent turns share the main model's `max_response_tokens` output limit, including any reasoning tokens counted toward that limit by the provider. The default `0` sends no limit, so the provider's model default applies; native Anthropic, which requires a limit, uses the model's advertised output limit (or `8192` when unknown). They do not apply a separate voice-specific token cap.


## Configuration Snippet

```toml
[voice_settings.mode]
input_mode = "stt"

[voice_settings.classic.runtime]
vad_backend = "rknn"
vad_model_path = "/usr/lib/aico/models/silero_vad_6_2_encoder_rv1106_w8a8_v1.rknn"
vad_helper_path = "/usr/lib/aico/rknn_vad"
vad_speech_threshold = 0.5
min_speech_ms = 300
# Optional Classic Smart Turn (leave unset for silence-only Silero endpointing):
# turn_detection_model_path = "/usr/lib/aico/models/smart-turn-v3.2-dyt-4s-rv1106-int8-mmse.rknn"
# turn_detection_helper_path = "/usr/lib/aico/smart_turn_helper"
# turn_detection_threshold = 0.5
# turn_detection_analyze_silence_ms = 600
# turn_detection_silence_fallback_ms = 3000
tap_wakeup_enabled = true
keyword_wakeup_enabled = true
voice_followup_enabled = true
voice_followup_timeout_ms = 5000
voice_first_turn_timeout_ms = 10000
voice_max_turns = 0
voice_interrupt_on_wakeup = true
voice_streaming_tts_enabled = true
voice_tool_call_speech = true

[voice_settings.classic.audio]
socket = "/run/audio_service/audio_service.sock"
sample_rate = 16000
channels = 1
bit_width = 16
backend = "auto"

[voice_settings.classic.stt.providers.openai-main]
type = "openai-whisper"
api_key = "$OPENAI_API_KEY"
model = "whisper-1"

[voice_settings.classic.stt]
provider = "openai-main"

# OpenRouter alternative:
# [voice_settings.classic.stt.providers.openrouter-main]
# type = "openrouter"
# api_key = "$OPENROUTER_API_KEY"
# model = "qwen/qwen3-asr-flash-2026-02-10"
# Set [voice_settings.classic.stt].provider = "openrouter-main" to select it.

[voice_settings.classic.tts.providers.alicloud-main]
type = "alicloud"
api_key = "$DASHSCOPE_API_KEY"
model = "qwen3-tts-flash-realtime"
voice_id = "Cherry"
emotion = "happy"

[voice_settings.classic.tts]
provider = "alicloud-main"
speed = 1.0
```

### Tool Call Speech

When `voice_tool_call_speech = true`, the runtime will asynchronously TTS and play the `content` of tool call events when they arrive. This `content` comes only from the assistant content in the same LLM tool-call response, not from tool parameters.

The speech parser streams leading `<tts>...</tts>` blocks before the tool call
finishes. Tool-event speech is a fallback for tagged content that was not
streamed. The next spoken block takes over immediately: the runtime cancels the
previous synthesis session and stops its queued playback before starting the
new block. A tool response ending does not itself cut off speech; replacement
occurs when the next spoken block begins. Pending asynchronous tool speech
cannot start late and replace a newer answer.

If the LLM does not generate assistant content in the same response as the tool call, that tool call remains silent. The runtime does not derive short speech announcements from `speech`, `description`, or other context fields in tool parameters.

## TTS Provider Usage

### Local LtVox (default)

The Classic voice template selects `ltvox-local`. The board runs
`/usr/lib/aico/ltvox` offline with embedded Mandarin and English voices.
The Agent also checks `PATH` for a compatible executable. Existing Ekho or cloud
selections are preserved. A config without a TTS selection still leaves speech
disabled. Realtime voice settings are independent.

```toml
[voice_settings.classic.tts]
provider = "ltvox-local"
speed = 1.0

[voice_settings.classic.tts.providers.ltvox-local]
type = "ltvox"
```

The Agent sends up to 160 characters per sentence to the CLI over stdin.
Voice 02, preset 1 produces 16 kHz mono PCM16 directly on stdout, with no
extra attenuation. Playback starts while synthesis continues. Interrupting
speech stops the process and buffered playback. The global speed maps to the
nearest LtVox step between 0.6 and 1.5, clamping values outside that range.
Bracketed text such as citations cannot change the voice or speed.

Aico uses /ˈaɪkoʊ/ in both languages. Unmapped Han characters are spoken
as 生僻字 so the rest of the sentence is retained. For the pronunciation
tests and build instructions, see [LtVox](../../scripts/debian-apps/ltvox/README.md).

### Local Ekho

Select `ekho-local` to use the optional Ekho adapter. The Debian application build cross-compiles
[Ekho](https://github.com/hgneng/ekho) and stages its Mandarin voice data;
`aico-business` installs the executable at `/usr/lib/aico/ekho` and data at
`/usr/share/aico/ekho-data`. Debian supplies the Flite SLT runtime and voice,
libsndfile, Sonic, and mpg123 dependencies. See the
[build inputs and Flite SLT patch](../../scripts/debian-apps/ekho/README.md)
and [package installation](../09-ota/debian-package.md).
The Agent prefers `/usr/lib/aico/ekho`, then finds `ekho` on `PATH` or checks
`/usr/local/bin/ekho` and `/userdata/ekho/bin/ekho` for manual installations.

```toml
[voice_settings.classic.tts]
provider = "ekho-local"
speed = 1.0

[voice_settings.classic.tts.providers.ekho-local]
type = "ekho"
```

No API key is needed. The bilingual baseline is equivalent to
`ekho -v Mandarin -s 20 --english-speed -10 -a 0`. The Agent selects
`-v English` for synthesis chunks containing Latin letters without letters
from other scripts. This sends the complete chunk, including numbers, decimals,
dates, currencies, and percentages, to Flite's English text normalization.
Mandarin mode would convert those digits to Chinese before its English fallback.
Chinese and mixed Chinese/English chunks keep `-v Mandarin`. Digit-only chunks
inherit the preceding chunk's language; a new session and `ResetBuffer` default
to Mandarin. This also preserves English pronunciation across the 160-character
chunk limit. For direct CLI use, pass `-v English` explicitly when all text
should be read in English. The bundled patch selects the American English
female voice `slt` through Flite's `register_cmu_us_slt()` in `src/english.cpp`,
including English phrases embedded in Mandarin input. Single letters within
Mandarin-mode chunks retain Ekho's alphabet recordings. English PCM is resampled
to the selected voice's source rate and given a calibrated 2x amplitude gain
with PCM16 saturation before the common output processing, bringing English
loudness close to Mandarin.
This gain applies only to Flite English audio. `speed` is
relative to this preset: Ekho's `-s` is `round(120 * speed - 100)`, while
`--english-speed -10` stays fixed. For Flite, this is a 10% reduction relative
to SLT's natural speaking rate before Ekho's common speed processing. It does
not preserve the old eSpeak voice's exact duration. Cloud-only voice/model
fields are ignored.

The device integration was validated with Ekho 9.0 at upstream commit
[`796241e`](https://github.com/hgneng/ekho/commit/796241e13e4c52fff2055128575ce68164f89d8e).
Before selecting the provider, run a synthesis check as the Agent's service
user, with the same `PATH` and voice-data access:

```bash
printf '%s\n' '你好。Hello, this is Ekho.' | \
  /usr/lib/aico/ekho -v Mandarin -s 20 --english-speed -10 -a 0 \
    --samplerate 22050 -f - -o /tmp/ekho-smoke.wav
```

This checks synthesis only. Verify speaker routing and volume separately with
the configured audio backend, then remove `/tmp/ekho-smoke.wav`. Keep `-a 0`
after `--english-speed`: Ekho 9.0's option parser otherwise applies the English
speed value to volume as well. The package includes the exact upstream source
archive, patch, build inputs, and original code/voice licenses under
`/usr/share/doc/aico-business/ekho/`. An independently installed upstream build
does not automatically select this English voice.

Incoming LLM fragments are buffered to Chinese/English sentence punctuation or
newlines. English periods use lookahead to preserve decimals and common
abbreviations, and end sentences before adjacent Chinese text even without a
space. Unpunctuated text is limited to 160 characters per synthesis,
preferring whitespace or clause punctuation when available. A flush or the end
of a speech block emits any remaining text. A synthesis worker prepares the next
sentence while a separate playback worker sends the current sentence's PCM.
The handoff allows at most two sentence WAVs (current and next), one queued text
sentence, and one synthesis process per session. A full queue applies backpressure
to text input. Playback order is preserved; cancellation kills the active
subprocess, stops playback, and removes both WAVs. Synthesis and playback errors
are retained by `Err`, `Flush`, and `Close`.

`WriteText` queues complete sentences without waiting for playback when capacity
is available. `Flush` emits the incomplete tail and waits for preceding PCM
writes without ending playback; `Close` also joins both workers and drains the
sink once. Prefetch can hide the next sentence's synthesis time when text arrives
early enough; it does not reduce the first sentence's synthesis latency.

The Agent invokes `ekho` directly with text on stdin. It creates one temporary
seekable WAV per sentence, reads 22050 Hz mono PCM16 in small blocks, and removes
the WAV on success, failure, or cancellation. The existing audio backend
resamples to its configured playback rate. Ekho declares a fixed mono PCM16
layout; its synthesis and playback sessions use that layout even when the
general audio configuration selects stereo or another bit width. Device audio
writes are paced near real time to respect the audio service's bounded queue; desktop file playback
does not need this pacing. `ekho-say` and its separate `aplay`
process are not used. This provides sentence streaming, rather than audio
streaming within an unfinished sentence.

### Streaming sessions and cloud providers

The selected provider name lives in `[voice_settings.classic.tts]`; provider-specific fields live in its `[voice_settings.classic.tts.providers.<name>]` record. See [Agent Configuration Reference](configuration.md#voice_settingsclassicstt-and-voice_settingsclassictts) for full details. The following examples omit `api_key` and only show adapter behavior-related configuration.

All TTS providers are called through a unified streaming session: the Agent writes LLM output fragments to the adapter, and the adapter decides when to send to the backend. Fish Audio, Alicloud, and Volcengine are true streaming WebSocket links; the Minimax WebSocket adapter buffers internally at sentence boundaries before sending, so the upper layer doesn't need to distinguish between “true streaming” or “sentence-level streaming”. The runtime can switch providers via `POST /api/settings/tts`; playback that has already started will continue using the old provider, and subsequent requests will use the new provider.

Classic foreground responses begin with one `<tts>...</tts>` block, followed by the user-facing text. This applies both to final answers and to progress content emitted with tool calls. The spoken and visible forms do not need to be identical. [Workers](foreground-background-agents.md) return written answers without speech markup. They can report quiet milestones with `<progress>...</progress>` or request a spoken update with `<commentary>...</commentary>` on GPT-Live client delegations. The foreground handles speech.

A leading TTS block streams as its bytes arrive. If another block starts before visible text, it replaces the earlier speech immediately; the prompt still calls for exactly one leading block per response. When a closing `</tts>` tag arrives, the runtime flushes the provider so short MiniMax speech does not wait for the remaining visible response. At a tool-call response boundary, the streamed block is finalized before the tool event is handled, preventing the same progress speech from being played again through the tool-event path while still preserving `voice_tool_call_speech` and tool-specific suppression such as `wait_for_wakeup`. Tags after visible text and missing closing tags remain runtime compatibility fallbacks for older or malformed model output, but they are not valid prompt output. If the model omits the closing tag, the response boundary acts as an implicit `</tts>` and flushes the remaining speech instead of dropping it.

A final response with no `<tts>` tag at all breaks this protocol. Because the user would otherwise see the text and hear nothing, the runtime speaks a short fallback derived from the visible text: whole leading sentences within 100 characters, with reasoning, code blocks, links and Markdown removed, cut at a clause or the limit when the first sentence is longer. It is spoken after the response completes, through the same final-speech path and delivery reporting as a tagged block, and logs a warning. An explicit empty `<tts></tts>` block stays silent, as does a turn that requests standby. Tool-call progress without a tag is not spoken.

```toml
# Minimax WebSocket
[voice_settings.classic.tts]
provider = "minimax-main"
speed = 1.0

[voice_settings.classic.tts.providers.minimax-main]
type = "minimax"
model = "speech-2.8-hd"
voice_id = "male-qn-qingse"
emotion = "happy"
```

```toml
# Fish Audio WebSocket
[voice_settings.classic.tts]
provider = "fish-main"
speed = 1.0

[voice_settings.classic.tts.providers.fish-main]
type = "fish-audio"
model = "s2-pro"
reference_id = "98655a12fa944e26b274c535e5e03842"
```

```toml
# Alicloud Qwen-TTS Realtime
[voice_settings.classic.tts]
provider = "alicloud-main"
speed = 1.0

[voice_settings.classic.tts.providers.alicloud-main]
type = "alicloud"
model = "qwen3-tts-flash-realtime"
voice_id = "Cherry"
```

```toml
# Volcengine WebSocket Bidirectional Streaming V3
[voice_settings.classic.tts]
provider = "volcengine-main"
speed = 1.0

[voice_settings.classic.tts.providers.volcengine-main]
type = "volcengine"
model = "seed-tts-2.0"
voice_id = "zh_female_vv_uranus_bigtts"
```

## Dependencies

- `audio.backend` selects both recording and playback. `auto` uses `audio_service` on the board and the local backend in desktop/PC Agent mode through the ADB input backend or environment bridge;
- `audio_service` must be running when `audio.backend = "audio_service"`;
- the local recording backend uses SoX `rec` or `ffmpeg` (AVFoundation) on macOS and `pw-record`, `parec`, `arecord`, SoX `rec`, or `ffmpeg` (PulseAudio) on Linux. Playback uses `afplay`/`ffplay` on macOS, `pw-play`/`paplay`/`aplay`/`ffplay` on Linux, and PowerShell on Windows. The first available command is selected. Local recording is not currently available on Windows;
- `rknn_vad` / `cpu_vad` helper must be executable; when `vad_backend="rknn"`, `vad_model_path` points to a converted encoder RKNN; when `vad_backend="cpu"`, helper defaults to `/usr/lib/aico/cpu_vad`;
- when Classic Smart Turn is enabled, `smart_turn_helper` must be executable and at least one of `turn_detection_model_path` and `turn_detection_helper_path` must be set; leave both empty to keep silence-only Silero endpointing;
- cloud STT/TTS require external API keys; LtVox embeds its voice data and Ekho requires its executable and voice data;
- In STT mode, double-tap the device button to start a continuous voice session. Set `tap_wakeup_enabled = false` to ignore that button only (Realtime `/api/chat` activation is unchanged).

VAD and Smart Turn helpers can be verified directly on the board:

```bash
/usr/lib/aico/rknn_vad --model /usr/lib/aico/models/silero_vad_6_2_encoder_rv1106_w8a8_v1.rknn --weights /usr/lib/aico/models/silero_vad_6_2_lstm_decoder_weights.bin --self-test
/usr/lib/aico/cpu_vad --weights /usr/lib/aico/models/silero_vad_6_2_lstm_decoder_weights.bin --self-test
/usr/lib/aico/smart_turn_helper --model /usr/lib/aico/models/smart-turn-v3.2-dyt-4s-rv1106-int8-mmse.rknn --self-test
```

On success, helpers output a line `P <probability>`; if there are still RKNN input configuration issues, they output `ERR ...`.

## Known Limitations

- Web UI and device voice interactions share one Agent runtime, so only one Agent run can execute at a time;
