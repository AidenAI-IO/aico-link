# TinyASR integration for Aico Link

TinyASR is a bundled, opt-in Classic provider. The `aico-business` package
installs the RV1106 worker, private RKNN runtime and Simplified Chinese models
together. [Select it in the Agent](#try-in-the-agent) without downloading
anything on the board. Updating firmware does not switch your STT provider.

With the default VAD executable path, Classic preloads one worker for both
Silero and single-pass Simplified Chinese ASR. The worker stays
resident until the dialog is closed or replaced, not just until the user
stops talking. This does not make the LLM offline.

The separate `aico-tinyasr` repository owns
the recognizer, protocol, benchmark and conversion tools. Its Classic build
embeds [aico-vad](https://github.com/AidenAI-IO/aico-vad). The Go provider
and session lifecycle remain here. Selecting cloud STT uses
standalone Silero instead of loading TinyASR.

Classic requires the RV1106 RKNN build for Silero. The ASR model
uses an INT16 feature embedding and, by default, 15 INT8 Zipformer layers
on the NPU. Mixed placement (`TINYASR_CPU_LAYERS=4`) moves
selected layers to the Cortex-A7 to trade CPU time and RAM for lower CMA.

## Classic streaming

The private `--classic rknn MODEL WEIGHTS --serve` protocol starts with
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

Normal firmware builds use the [pinned deployment inputs](../assets/business/tinyasr/README.md)
and fetch the verified Chinese runtime pack during the Debian apps stage.
They do not require the private helper sources, Rust or RKNN Toolkit2.
The following steps are for rebuilding the deployment inputs.

From the firmware repository root, with Python 3.10+, curl, ffmpeg, Rust 1.95 and a
C++11 compiler, point to the two separate checkouts. `--vad-dir` is required
for the Agent's combined worker. Keep `--output` to reuse firmware-local
caches and exported models. Use a helper supporting `CLASSIC 1` and
`aico-vad` with the Silero C interface (tested at `2c18049`).

```sh
ASR=../aico-tinyasr
VAD=../aico-vad
python3 "$ASR/build.py" --output output/tinyasr
ffmpeg -loglevel error -i tests/config_web_live/fixtures/stt_weather_zh.wav \
  -ar 16000 -ac 1 -f s16le output/tinyasr/weather.pcm
output/tinyasr/host/tinyasr_helper --benchmark < output/tinyasr/weather.pcm
```

Expect `今天天气很好，我们去公园散步吧` (punctuation may differ).
Benchmark file input, not live microphone input: the reported decode time
includes stdin reads and the final flush. RTF is decode seconds per second
of audio, excluding initial `.tzf` load but including layer binding in the
RKNN build. Measure both on the target.

The host build above tests ASR only. For Classic, install
`g++-arm-linux-gnueabihf` and `libc6-dev-armhf-cross` on a Debian build
host with Rust. Follow the conversion guide in `rknn/README.md`
in the TinyASR checkout. Set `work` there to the absolute path of this
firmware checkout's `output/tinyasr/probe`. Then from the firmware root:

```sh
rustup target add armv7-unknown-linux-gnueabihf
python3 "$ASR/build.py" --rknn --vad-dir "$VAD" --output output/tinyasr \
  --rknn-include third_party/rknpu2/v2.5.0/include \
  --rknn-runtime assets/business/tinyasr
```

The compiler may warn about `+neon`; the upstream ARMv7 assembly needs it.
Check `arm-linux-gnueabihf-readelf -d output/tinyasr/rknn/tinyasr_helper`
for `RUNPATH` set to `$ORIGIN`. When refreshing the pinned inputs, replace
the helper, license and RKNN graphs together in `assets/business/tinyasr/`
and regenerate `SHA256SUMS` there with:

```sh
(
  cd assets/business/tinyasr || exit 1
  sha256sum tinyasr_helper librknnmrt.so LICENSE.tinyasr models/*.rknn models/layers/*.rknn > SHA256SUMS
)
```

Keep the model revision and archive digest in
`scripts/debian-apps/container-install-tinyasr.sh` in sync with `build.py`.
For a development deployment, copy `assets/business/tinyasr/librknnmrt.so`
beside `output/tinyasr/rknn/tinyasr_helper` and deploy that directory.
For the file test, also copy `output/tinyasr/weather.pcm` to the board
alongside `tinyasr_helper`; the
fixture is not part of the bundle. Keep the unpacked model on disk rather
than tmpfs on memory-constrained devices. Run the file test before enabling
the provider. Check `MemAvailable` and the helper's
peak RSS (`VmHWM` on Linux), not just free CMA. Do not substitute emulator
timings for board data. For example, from the unpacked helper directory:

```sh
grep -E '^(MemAvailable|CmaAllocated|CmaTotal):' /proc/meminfo
./tinyasr_helper --benchmark < weather.pcm
```

Before running Go tests, generate the
[embedded Agent web assets](../docs/01-getting-started/build.md) from
the firmware root with `bash scripts/build-agent-webui.sh`.

The optional board test feeds the Chinese fixture and trailing silence
twice through the same worker and the Agent's RKNN VAD, without opening
the microphone or contacting a cloud provider. Cross-compile it in `src/agent`:

```sh
GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go test -c -ldflags="-s -w" \
  -o ../../output/tinyasr/rknn/agent.test ./internal/agent
```

Copy the test bundle to a temporary directory on eMMC. Within that directory
also copy `tests/config_web_live/fixtures/stt_weather_zh.wav` at the same
relative path as in the repo. Use the RKNN build and the board's installed
Silero model files. Stop other TinyASR workers first:

```sh
export PATH="$PWD:$PATH"
mkdir -p src/agent/internal/agent
cd src/agent/internal/agent
AICO_TEST_TINYASR=rknn AICO_TEST_TINYASR_PACED=1 agent.test -test.v -test.run '^TestTinyASRSilero$'
```

In a separate RV1106 Classic capture-loop A/B, a mock `audio_service` sent
32 ms packets over a Unix socket: 256 quiet frames, then the weather fixture
and trailing silence, twice per build. Both paths ended at 66,048 samples
and returned the same words (punctuation varied). UI Grounding, Smart Turn
and audio archiving were off. The control used optimized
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

## Try in the Agent

In Config Web, choose **Voice → Classic → Speech to text → TinyASR**
and select Chinese. Keep the configured TTS provider. The firmware omits
UI-DETR to leave space for the worker in the board's 100 MiB CMA pool;
old `ui_grounding_enabled` values have no effect.

For manual configuration, update the following sections in place:

```toml
[voice_settings.mode]
input_mode = "stt"

[voice_settings.classic.runtime]
turn_detection_model_path = ""
turn_detection_helper_path = ""
silence_ms = 550

[voice_settings.classic.stt.providers.tinyasr-local]
type = "tinyasr"

[voice_settings.classic.stt]
provider = "tinyasr-local"
language = "zh"
```

Both Smart Turn paths must be empty for silence-only endpointing. The
Silero encoder always uses RKNN, independently of ASR layer placement.
To revert, reselect
the previous STT provider and restore the previous runtime settings.
