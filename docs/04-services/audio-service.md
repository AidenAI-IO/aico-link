---
sidebar_position: 5
---

# Audio Service: Audio Recording and Playback Service

`audio_service` is a long-running C++ service that provides recording, playback, and volume control capabilities. The Go Agent's device voice pipeline and the `audio_volume` tool call this service through a Unix domain socket.

## Default Parameters

| Parameter | Default Value |
| --- | --- |
| Socket | `/run/audio_service/audio_service.sock` |
| Log | `/var/log/audio_service/audio_service.log` |
| Binary | `/usr/lib/aico/audio_service` |
| Volume state file | `/userdata/audio_service/playback_volume` |

## Command-line Parameters

```text
audio_service [--socket PATH] [--volume-state PATH]
```

| Parameter | Description |
| --- | --- |
| `--socket PATH` | Unix domain socket path for service communication |
| `--volume-state PATH` | File path for persisting playback volume across restarts; default `/userdata/audio_service/playback_volume` |

When run directly during development, it also defaults to `/run/audio_service/audio_service.sock`, which can be overridden via a parameter or environment variable:

```bash
AUDIO_SERVICE_SOCKET=/tmp/audio_service.sock /usr/lib/aico/audio_service
/usr/lib/aico/audio_service --socket /tmp/audio_service.sock
```

## Startup

```bash
systemctl start aico-audio.service
systemctl status aico-audio.service --no-pager
systemctl restart aico-audio.service
```

## CLI

```text
audio_service_cli [--socket PATH] <command>

Commands:
  health
  record-stream [--seconds N]
  play-stream [--rate N] [--ch N] [--bits N]
  get-volume
  set-volume --volume N
```

Examples:

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock health
audio_service_cli --socket /run/audio_service/audio_service.sock get-volume
audio_service_cli --socket /run/audio_service/audio_service.sock set-volume --volume 80
```

Recording:

```bash
audio_service_cli --socket /run/audio_service/audio_service.sock record-stream --seconds 3 > /tmp/record.pcm
```

Playback:

```bash
cat /tmp/record.pcm | audio_service_cli --socket /run/audio_service/audio_service.sock play-stream --rate 16000 --ch 1 --bits 16
```

## Agent Configuration

```toml
[voice_settings.classic.audio]
socket = "/run/audio_service/audio_service.sock"
sample_rate = 16000
channels = 1
bit_width = 16
mic_sensitivity = "low"
```

In voice mode, the Agent uses the audio service to:

1. Start a recording session;
2. Read PCM chunks;
3. Detect speech boundaries with RKNN Silero VAD;
4. Start a playback session and write PCM when playback is needed.

Each time capture opens or reinitializes, the service sets and verifies two
RV1106 ALSA controls on each channel before enabling capture: `ADC MIC` gain
`3` (+12 dB) and `ADC ALC` gain `10`. Deep sleep can reset the microphone
preamp to `0` even when ALC reads back correctly. Capture then returns PCM
with a large DC offset instead of speech. A failed write or readback stops
initialization.

All three sensitivity levels use ALC `10` rather than the boot setting `26`.
Higher analog gain can clip the
onboard speaker's echo before VQE, distorting it relative to the digital
reference and causing the echo canceller to reset. Playback can start at any
time, so the ADC setting stays fixed even between replies.

After VQE, Low (also the default), Medium and High multiply PCM16 samples by
8, 16 and 32 respectively, saturating at the PCM16 limits. This restores the
nominal gain of the previous `22`/`26`/`30` ADC settings (1.5 dB per step).
This is not a distance filter: quiet nearby speech also gets quieter.

To verify recovery, double-tap to wake the board from deep sleep and check
the controls during the first recording. Look for `mic_gain_verified` with
`alc=10 mic=3` in `/var/log/audio_service/audio_service.log`:

```bash
amixer -c rv1106acodec sget 'ADC MIC Left Gain'
amixer -c rv1106acodec sget 'ADC MIC Right Gain'
amixer -c rv1106acodec sget 'ADC ALC Left'
amixer -c rv1106acodec sget 'ADC ALC Right'
```

## Compare board microphone recordings

Open **Debug → Microphone** (`/debug#microphone`) in the Agent Web UI. Choose a
mode, click **Start recording**, then **Stop recording** or wait 60 seconds.
Play the latest clip for each mode in the browser or use **Download WAV**
before leaving the tab. Both clips are 16 kHz mono PCM16. The Agent does not
use the browser microphone, send audio to STT, or save the clips on the board.

- **Processed** uses the normal voice path, including VQE/AEC and the configured
  microphone sensitivity.
- **Raw** copies the ADC microphone channel without mixing in the digital
  playback reference. It skips VQE/AEC and digital gain, so it may sound
  much quieter. Both modes use the same preamp and ALC settings.

Update the Agent and `audio_service` together. The `start_debug_recording`
socket operation takes `mode` (`processed` or `raw`) and refuses to replace an
active recording. Finish any voice session first. Leaving the tab during
capture cancels the recording.

## Capture Voice Processing (VQE)

Except for raw debug capture, recording sessions enable the Rockchip VQE pipeline configured by
`/usr/share/aico/audio/config_aivqe.json`
(`overlay-debian/usr/share/aico/audio/config_aivqe.json`). AEC uses the
digital loopback of the playback path as its reference. The other enabled
stages are residual echo suppression (`aes`), noise reduction (`anr`),
and dereverberation (`dereverb`).

Several settings in this file are tuned for capture quality with the onboard
microphone:

- `aes.thd_flag` enables harmonic echo suppression for distortion from the
  onboard speaker. Hard suppression stays off to preserve speech during playback.
- `howl` is disabled. The device never plays the microphone back through the
  speaker in real time, and with the speaker silent this stage added stationary
  tones (about 2.4, 4.0, 5.6, and 7.2 kHz) and raised the noise floor by about
  25 dB.
- `anr.fGmin` is `0.2` (about -14 dB) instead of `0.01`. The lower floor
  gated the background to digital silence and cut weak syllables and word
  endings.
- Automatic gain control (`agc`) is disabled by default so VQE does not boost
  background speech during pauses. Adjust `mic_sensitivity` to change the
  fixed gain after VQE.

Deploy the matching `config_aivqe.json` and `audio_service` together. The VQE
profile ships with the base rootfs, so updating only the business package
leaves the device's echo suppression and AGC settings unchanged.

To check echo on a board, start `record-stream` before `play-stream` and
keep recording until playback drains. Use a known speech clip with pauses,
keep speaker volume and microphone sensitivity fixed, and leave the room
quiet for the first pass. Compare the first 300 ms of each phrase as well as
the whole recording against the idle noise floor. Check the audio service log
for `echo canceller` reset warnings. Repeat with someone speaking over the
clip: suppressing local speech is not a successful echo test. The CLI omits
`mic_sensitivity`, so use the Agent to check Medium and High too.

## Processed recording

For 16 or 24 kHz mono PCM16, the service captures at 16 kHz with Rockchip
VQE noise reduction and echo cancellation. It converts to the requested
rate, applies microphone sensitivity and queues the PCM for delivery.
The capture loop does not submit neural inference jobs.

`stop_recording` requests capture shutdown; clients must continue reading until
`end_of_stream` before closing the session. The CLI writes this final PCM to
stdout, and the Agent includes it before finalizing streaming STT and in the
fallback WAV/audio archive. A missing EOF is reported as a drain error rather
than silently accepting a truncated recording.

## Playback Loudness Normalization

Before sending mono or stereo PCM16 to the player, `audio_service` adjusts
speech toward an RMS level of -9 dBFS. This applies to all device playback,
including streaming TTS, realtime replies, prompts and `play-stream`. Other
sample formats pass through unchanged. The service does not change the
user's volume setting or microphone gain.

Each session measures 20 ms windows independently of provider packet sizes
and flushes the last partial window at end of stream. The gain follows louder
speech faster than quieter speech and stops adapting below -50 dBFS to avoid
raising the gain during pauses. Both channels share a gain capped at 8× and
further limited to keep sample peaks below full scale. Very quiet or peaky
clips may therefore remain below the target.

To check on a board, play the same speech at two different input levels with
`play-stream`, keeping the speaker volume fixed. Compare the first syllable,
pauses and word endings as well as the overall level.

## Volume

`audio_service` exposes a logical volume of `0..100`. The underlying device maximum volume can be initialized with:

```bash
scripts/board/setup_audio_volume.sh
```

See [Volume Initialization and Adjustment](../08-operations/audio-volume.md) for details.
