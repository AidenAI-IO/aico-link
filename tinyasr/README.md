# TinyASR integration for Aico Link

TinyASR is an opt-in Classic provider. The standard firmware does not
bundle `tinyasr_helper` or the recognition models. If you already have a
compatible bundle, skip to [installation](#try-in-the-agent). Otherwise the
build instructions require separate access to the helper sources.

Install the matching Agent and `tinyasr_helper` together. When the default
VAD executable path is selected, Classic preloads one worker for both the
firmware Silero and single-pass Simplified Chinese ASR. The worker stays
resident until the dialog is closed or replaced, not just until the user
stops talking. This does not make the LLM offline.

The separate `aico-tinyasr` repository owns
the recognizer, protocol, benchmark and conversion tools. Its Classic build
embeds [aico-vad](https://github.com/AidenAI-IO/aico-vad). The Go provider,
session lifecycle and board debugger remain here. Selecting cloud STT uses
standalone Silero instead of loading TinyASR.

The default helper build runs on CPU. The optional RV1106 build
uses an INT16 feature embedding and, by default, 15 INT8 Zipformer layers
on the NPU. Mixed placement (`TINYASR_CPU_LAYERS=4`) moves
selected layers to the Cortex-A7 to trade CPU time and RAM for lower CMA.

## Classic streaming

The private `--classic BACKEND MODEL WEIGHTS --serve` protocol starts with
`CLASSIC 1`. Older helpers are rejected at readiness. In the listening loop,
Go sends two 512-sample frames per request (`V`, frame count, 16 kHz mono
PCM16LE) and receives one little-endian float32 probability per frame. This
can delay endpoint notification by up to one frame. While monitoring for
barge-in, Go sends single frames and does not start speculative decoding.
The Agent still owns minimum speech, silence, Smart Turn, speaker admission,
the mic and interruptions. It exposes final text only.

Once speech is confirmed, the Agent queues the last N samples already seen
by the worker (`A`, little-endian u32 count), first at about 800 ms and then
every 640 ms. A bounded queue lets ASR overlap subsequent Silero work. Only
after admission does `F` send the remaining count and PCM (including any
manual-stop tail); the reply is byte-counted UTF-8. `R` discards the turn,
resets Silero and acknowledges `OK`; `Q` exits. A turn is limited to 30 s.
There is no second endpoint detector, cloud STT or second pass.

Explicit custom VAD executables retain separate VAD and one-shot STT.
Standalone and config-test transcription use raw PCM16LE on stdin; EOF
flushes the decoder and stdout contains the final text. Concurrent attempts
to load a second model in one Agent fail fast, including config tests while
the resident worker owns the model.

## Build and verify

From the firmware repository root, with Python 3.10+, curl, Rust 1.95 and a
C++11 compiler, point to the two separate checkouts. `--vad-dir` is required
for the Agent's combined worker. Keep `--output` to reuse firmware-local
caches and exported models. Use a helper supporting `CLASSIC 1` and
`aico-vad` with the Silero C interface (tested at `2c18049`).

```sh
ASR=../aico-tinyasr
VAD=../aico-vad
python3 "$ASR/build.py" --vad-dir "$VAD" --output output/tinyasr
ffmpeg -loglevel error -i tests/config_web_live/fixtures/stt_weather_zh.wav \
  -ar 16000 -ac 1 -f s16le output/tinyasr/weather.pcm
output/tinyasr/host/tinyasr_helper --benchmark < output/tinyasr/weather.pcm
```

Expect `今天天气很好，我们去公园散步吧` (punctuation may differ).
Benchmark file input, not live microphone input: the reported decode time
includes stdin reads and the final flush. RTF is decode seconds per second
of audio, excluding initial `.tzf` load but including layer binding in the
RKNN build. Measure both on the target.

For a Linux armhf cross-build, install `g++-arm-linux-gnueabihf` and
`libc6-dev-armhf-cross` on a Debian build host with Rust:

```sh
rustup target add armv7-unknown-linux-gnueabihf
python3 "$ASR/build.py" --armhf --vad-dir "$VAD" --output output/tinyasr
```

For RKNN, follow the conversion guide in `rknn/README.md`
in the TinyASR checkout. Set `work` there to the absolute path of this
firmware checkout's `output/tinyasr/probe`. Then from the firmware root:

```sh
python3 "$ASR/build.py" --rknn --vad-dir "$VAD" --output output/tinyasr \
  --rknn-include third_party/rknpu2/v2.5.0/include \
  --rknn-runtime assets/business/models/ui-detr
```

The compiler may warn about `+neon`; the upstream ARMv7 assembly needs it.
Use the entire `output/tinyasr/armhf/` directory for CPU, or the entire
`output/tinyasr/rknn/` for the hybrid build. Keep the unpacked model
on disk rather than tmpfs on memory-constrained devices. Run the same file
test there before enabling the provider. Check `MemAvailable` and the helper's
peak RSS (`VmHWM` on Linux), not just free CMA. Do not substitute emulator
timings for board data. For example, from the unpacked helper directory:

```sh
grep -E '^(MemAvailable|CmaAllocated|CmaTotal):' /proc/meminfo
./tinyasr_helper --benchmark < weather.pcm
```

Before running Go tests or building the debugger directly, generate the
[embedded Agent web assets](../docs/01-getting-started/build.md) from
the firmware root with `bash scripts/build-agent-webui.sh`.

For the optional integration test, build the combined helper for the
same Linux environment as the Go test. In the project's Go test environment,
with `rustc` available for the helper build:

```sh
python3 "$ASR/build.py" --vad-dir "$VAD" --output output/tinyasr
export PATH="$PWD/output/tinyasr/host:$PATH"
cd src/agent
AICO_TEST_TINYASR=1 go test -v -count=1 -run '^TestTinyASRSilero$' ./internal/agent
```

The test feeds the Chinese fixture and trailing silence twice through the
same worker and the Agent's VAD, without forcing a flush. It does not
require a microphone, an API key, or NPU hardware.

For a board check, cross-compile this same test in `src/agent`:

```sh
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go test -c -ldflags="-s -w" \
  -o ../../output/tinyasr/rknn/agent.test ./internal/agent
```

Copy the test bundle to a temporary directory on eMMC. Within that directory
also copy `tests/config_web_live/fixtures/stt_weather_zh.wav` at the same
relative path as in the repo. Use the RKNN build and the board's installed
Silero model files. Stop other TinyASR workers and disable UI Grounding first:

```sh
export PATH="$PWD:$PATH"
mkdir -p src/agent/internal/agent
cd src/agent/internal/agent
AICO_TEST_TINYASR=rknn AICO_TEST_TINYASR_PACED=1 agent.test -test.v -test.run '^TestTinyASRSilero$'
```

In a separate RV1106 Classic capture-loop A/B, a mock `audio_service` sent
32 ms packets over a Unix socket: 256 quiet frames, then the weather fixture
and trailing silence, twice per build. Both paths ended at 66,048 samples
and returned the same words (punctuation varied). UI Grounding, Smart Turn,
audio archiving and the debugger were off. The control used optimized
standalone Silero, the previous socket and VAD IPC, and one-shot RKNN ASR.
The combined worker used all 15 NPU encoder layers.

| Capture-loop observation | Control | Combined |
|---|---:|---:|
| Go CPU, quiet open mic | 7.51% | 4.11% |
| Go + speech worker CPU, quiet open mic | 12.17% | 9.08% |
| Go + speech worker CPU during speech capture | 14.43% | 17.83% |
| Endpoint to prepared input, two runs | 4597 / 5360 ms | 122 / 151 ms |

CPU is relative to one core, excluding the simulator. Only the combined
worker runs ASR during capture. This is not a comparison of total CPU per
turn or energy use. Preloading took 3.93 s, outside the endpoint interval.
The combined worker added 67.14 MiB of CMA and reported a 22.86 MiB RSS
high-water mark. The short replay does not measure live echo or long-term
memory pressure.

Historical **one-shot** measurements, not resident memory budgets:
on an RV1106G3 with video and UI grounding running, the old test returned
`今天天气很好，我们去公园散步吧` in 36 s, including loading the CPU recognizer.
The standalone helper at nice +10 took 9.02 s to load and 16.55 s to decode
3.576 s (RTF 4.63). Peak RSS was 58.3 MiB **under memory pressure**: system
swap use rose by about 32 MiB during that run. These are single observations,
not typical timings or a RAM budget. This CPU path is not suitable for live
conversation on that configuration.

With the hybrid helper on `PATH` instead, the same
`AICO_TEST_TINYASR=rknn` test passed in 9.48 s with UI grounding on. Both
measurements include Silero, the silence endpoint and transcription of
66,048 samples. Neither measures live microphone latency.

## Board microphone debugger

This separate, temporary web service uses the board's `audio_service` socket,
the existing RKNN Silero helper, and `tinyasr_helper --serve` beside the debug
binary. Both the debugger and Classic keep the encoder, frontend and token
projection resident. Do not run them together. Turn off UI Grounding before starting it, and
avoid requesting explicit screenshot grounding during the test. The browser
does not need microphone permission. The resident worker
shares temporary NPU buffers across synchronous calls; it does not unload
weights on pauses. Copy `benchmark.py` from `aico-tinyasr` and run
`python3 benchmark.py --memory weather.pcm` on the board with the
debugger stopped to compare worker RSS, swap and system CMA.
Cross-build in the Go build environment:

```sh
cd src/agent
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o ../../output/tinyasr/rknn/tinyasr-debug ./cmd/tinyasr-debug
```

Copy the hybrid bundle to a private directory on the board. From that
directory, as the unprivileged board user with access to the audio socket:

```sh
systemd-run --user --collect --unit=tinyasr-debug --working-directory="$PWD" \
  --property=LimitCORE=0 "$PWD/tinyasr-debug"
```

For the lower-CMA experiment, add `--setenv=TINYASR_CPU_LAYERS=4` before
the executable. Restart the unit without that option for the faster all-NPU
encoder. The **ASR backend** row should report `11 NPU + 4 CPU` in mixed
mode. **Encoder layers** includes the time shown in **Of which CPU layers**.

To test a new RKNN Silero executable without replacing the Agent's installed
helper, add `--setenv=TINYASR_VAD_HELPER="$PWD/rknn_vad"` before the executable.
The board integration test below also accepts `TINYASR_VAD_HELPER`. Leave it
unset to use `/usr/lib/aico/rknn_vad`. Both use the installed encoder and weights.

From the testing computer, keep an SSH forward open. Do not expose the
microphone service to the LAN:

```sh
ssh -N -L 127.0.0.1:8877:127.0.0.1:8877 aico@<board-ip>
```

Open `http://127.0.0.1:8877/`. Before recording, select the silence threshold
(250–2,000 ms, default 550 ms, rounded up to a 32 ms Silero frame) and mode:

- **Continuous dictation** (page default): pauses finalize individual sentences
  without closing the board microphone. Uninterrupted speech is split every
  24 seconds to bound the model's history. Expand a sentence for its metrics
  and token times. **Stop** finishes the last sentence and closes the mic.
- **Single turn**: the first silence endpoint or 12 seconds ends the recording.

Press **Record**, wait for **Listening** and speak near the board. **Cancel**
discards the session. Closing the page also stops capture. The debugger sends
the first 800 ms for recognition, then one 640 ms chunk at a time. Live
transcript, tokens and timing are cumulative within each sentence. A short
utterance may only produce a final result. Session history lives only on the
page and is cleared by a new recording. Check that **Frontend backend** is
`RKNN`; a legacy bundle without `models/frontend.rknn` runs this part on CPU.
**Token projection** reports the joiner's backend and how many decisions
were rechecked on the CPU because the two leading scores were close. A
bundle without `models/joiner.rknn` uses the CPU for every decision.
Live partial text is specific to the debugger; Classic decodes incrementally
but publishes only the admitted final transcript. Token times are model emission
times, not word boundaries. To end the session, run
`systemctl --user stop tinyasr-debug` on the board and close the tunnel.
The transient unit is not enabled at boot. The UI Grounding setting persists
independently; turn it back on after stopping the debugger if desired.

For a two-sentence regression check without opening the microphone, cross-build
`go test -c` for `./cmd/tinyasr-debug` as `debug.test` using the ARM flags
above. Stop the debugger first so that its resident model releases CMA. On
the board, place `debug.test` beside `tinyasr_helper` and `weather.pcm`, then
run `AICO_TEST_TINYASR=rknn ./debug.test -test.v -test.run '^TestBoardContinuous$'`.
This feeds two copies of the fixture with a four-second pause through one
mock audio session, the installed Silero VAD and the real resident decoder.

## Try in the Agent

Stop the debugger and disable UI Grounding before loading the RKNN worker
on a 100 MiB CMA board. This configuration does not automatically unload
other NPU models. Use an Agent built from this revision. Place `tinyasr_helper` in `/usr/lib/aico/`
or on the Agent's trusted `PATH`, with the entire `models/` directory **relative to the binary**
and `LICENSE.tinyasr` alongside it. Do not set a user-supplied command or model
path in the configuration. Update the following sections in place, retaining
the configured TTS provider and the other settings:

```toml
[voice_settings.mode]
input_mode = "stt"

[voice_settings.classic.runtime]
vad_backend = "rknn"
turn_detection_model_path = ""
turn_detection_helper_path = ""
silence_ms = 550

[voice_settings.classic.stt.providers.tinyasr-local]
type = "tinyasr"

[voice_settings.classic.stt]
provider = "tinyasr-local"
language = "zh"
```

Both Smart Turn paths must be empty for silence-only endpointing. The board's
`rknn` setting above applies to **Silero** and requires the `--rknn` build.
Use `vad_backend = "cpu"` for a CPU-only build. The installed helper binary
determines TinyASR's backend. To revert, reselect
the previous STT provider and restore the previous runtime settings.
