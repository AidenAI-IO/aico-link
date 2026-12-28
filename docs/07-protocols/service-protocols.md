---
sidebar_position: 2
---

# Frame / Audio Service Protocol Reference

This page outlines the application protocols based on UDS envelope. For the common envelope, see [Unix Domain Socket Protocol](uds-protocol.md).

## Frame Service

Default socket:

- Direct development run: `/tmp/frame_service.sock`
- Debian service: `/run/frame_service/frame_service.sock`

### Operations

| op / command | Description |
| --- | --- |
| `health` | Returns service health status, capture mode, latest request sequence number, error messages, average latency, etc. |
| `latest_frame` | Captures one frame when idle or reads from continuous capture |
| `capture_session` | Keeps capture running on a dedicated connection without transmitting video |
| `video_stream` | Subscribes to raw/JPEG/H.264/H.265 frames on a dedicated connection |
| `render_grounding` | Paints a supplied JPEG without requesting a frame |
| `get_frame` | Retrieves the latest stream frame by sequence; otherwise returns `FRAME_NOT_FOUND` |
| `list_frames` | Lists the latest stream frame, or an empty list outside streaming |
| `restart` | Requests service to restart capture manager |

`latest_frame` accepts `format: "jpeg"` or `format: "raw"`, an optional
JPEG `quality` (defaults to `20`), an optional `crop_black` boolean, an
optional legacy `minimal_width`, and optional paired `screen_width` /
`screen_height` fields. When `crop_black` is true and current
screen dimensions are present, the service computes the largest centered crop
with that aspect ratio: either width or height remains equal to the source
frame. Without screen dimensions, both JPEG and raw responses detect centered
black bars on the horizontal and vertical axes and crop at most one axis.
`minimal_width` retains the legacy centered horizontal-only crop. Raw crops
preserve the source pixel format and align bounds to complete chroma samples.
When `crop_black` is omitted or false, no cropping is performed. The response
includes `source_width`, `source_height`, and the `crop_*` rectangle for
coordinate mapping.

JPEG `latest_frame` accepts an optional boolean `grounding`. Omit it or
set it to `false` for the unchanged single-image response. For example:

```json
{"type":"request","method":"latest_frame","format":"jpeg","fresh":true,"crop_black":true,"grounding":true}
```

On success the payload is the original JPEG (`frame.bytes` bytes) followed
by its marked JPEG (`grounding.bytes` bytes). Both use the same sequence,
crop and dimensions. The header's `grounding.elements` lists `id`, `center`
and `box` in cropped pixels, with exclusive right/bottom edges. `inference_us`
is the NPU time. With no controls, the second JPEG equals the first and the
list is empty. If grounding fails, capture still returns `OK` with only the
original, `grounding.bytes: 0`, empty `elements` and a `grounding.error`.
An older server omits `grounding` entirely. The option is not for raw frames
or video streams.

JPEG `latest_frame` also accepts `progress_v1: {}` or a `progress_v1` object
with `tap_x` and `tap_y` (integers from 0 to 1000). A supported NV12 DMA
capture appends `progress_v1_bytes` **after** both JPEGs (after the original
if no marked JPEG). The first 38,400 bytes are a row-major 40×80 grid of
little-endian uint32 Y, Cb, Cr sums over the original crop. Skip the top 8%
(round up), then sample every second pixel on each axis from each block's
top left. A valid tap adds row-major Y bytes in a clipped square ring around
the tap, excluding the inner 3% radius and including the outer 5% radius
(percent of crop width, rounded). An omitted length means no features.

For screen stability, the Agent sends an uncropped `latest_frame` with
`format: "raw"`, `fresh: true` and an optional `luma_grid` object:

```json
{"columns":40,"rows":80,"step":2,"ignore_top_percent":8,"source_width":1920,"source_height":1080,"x":716,"y":0,"width":488,"height":1080}
```

The active rectangle applies only to matching source dimensions; otherwise
the whole frame is used. After excluding the top percentage, each block is
sampled from its own top left with the requested step on both axes. A
`pixel_format: "luma_grid"` response gives grid dimensions in `width` and
`height`, limited to the region size. Each row-major block contains a
little-endian uint32 luminance sum and uint32 sample count. A 40×80 response
is 25,600 bytes. Older services or unsupported layouts return raw pixels;
the Agent computes the same means locally. Video subscriptions never use this format.

The production service reports `capture_mode: "on_demand"` and
`ring_buffer_size: 0`, `ring_buffer_used: 0` in `health`. `since_seq` remains
accepted for protocol compatibility, but every successful `latest_frame`
request outside continuous capture receives a newly assigned sequence number and
triggers a fresh capture. Concurrent on-demand captures are serialized. During
streaming, `latest_frame` shares the latest raw frame and its sequence; with
`since_seq`, it waits for a newer stream frame. Set `fresh: true` to wait for
a sequence newer than both `since_seq` and the latest at request time. If the
driver supplies a timestamp, the frame must also have been captured at or after
the request. The default is `false`. An omitted or zero `latest_frame`
`timeout_ms` allows 10 seconds for capture, including HDMI renegotiation.

`{"type":"request","method":"capture_session"}` returns a single `OK` response
on admission, not a frame or a readiness guarantee. Keep the connection open
and use other sockets for screenshots. Disconnect to release it. Sessions and
video subscribers share a capture worker. Health reports `active_capture_sessions`
and `active_video_streams` separately. The worker releases the latest frame and pauses
when both counts reach zero.

### Video Subscription

Send one request using the common envelope, then read consecutive response
messages from the same connection. The first response is a frame or an error;
there is no separate acknowledgement. Use separate connections for other
operations, and close the stream connection to unsubscribe.

```json
{"type":"request","method":"video_stream","format":"jpeg","fps":15,"quality":80,"timeout_ms":10000,"since_seq":"0","crop_black":false}
```

| Option | Default | Meaning |
| --- | --- | --- |
| `format` | `jpeg` | `jpeg`, `raw`, `h264`, or `h265` |
| `fps` | `15` | Integer output rate limit, 1–60 (1–30 for H.264/H.265); slow consumers skip source frames before encoding |
| `quality` | `80` | Integer JPEG quality, 1–100 |
| `bitrate` | `4000000` | H.264/H.265 target bits per second, integer 128000–20000000 |
| `timeout_ms` | `10000` | Integer frame wait budget, 1–60000 ms, excluding deliberate FPS pacing |
| `since_seq` | `"0"` | Only deliver source frames newer than this sequence |
| `crop_black` | `false` | Same cropping behavior as `latest_frame`; geometry hints are also accepted |

Each successful response uses the ordinary frame metadata and binary payload:

```json
{"type":"response","method":"video_stream","status":"OK","frame":{"seq":"42","capture_ts_ns":"1234567890","width":1920,"height":1080,"pixel_format":"jpeg","stride":0,"bytes":"12345","stale":false}}
```

H.264/H.265 responses use `pixel_format: "h264"` or `"h265"`, zero stride, no planes, and one
complete Annex B access unit per envelope. `capture_ts_ns` is the monotonic
source timestamp used to construct the 90 kHz RTP presentation clock. Each codec
requires the NV12 DMA path and `crop_black: false`. A temporary CPU-only source
frame is skipped without ending the subscription; its sequence still advances,
and the frame wait budget continues to apply. Optional `active_x`,
`active_y`, `active_width`, and `active_height` describe the subscription's
latest luma bounds, not necessarily those of the current frame. Detection runs
on the first encoded frame and at intervals of at least 200 ms (5 Hz), with
immediate resampling after capture resumes or source dimensions change.
`active_cached: true` marks reused bounds. They can map pixels but must not
be treated as a new orientation observation. The flag is absent for fresh
samples. Failed detection omits the bounds and flag until a later sample succeeds.
JPEG screenshots remain available from the same raw source during either
encoding mode. The browser preview
prefers H.265 Main over WebRTC and falls back to H.264 Baseline when HEVC
cannot be negotiated or decoded; MJPEG fallback remains disabled.

JPEG responses contain one complete JPEG per envelope. Raw responses retain the
capture pixel format, stride, and plane metadata. Sequences may have gaps when
frames are skipped. Different subscribers share the source sequence space.
A JPEG frame's bytes may be saved directly as a screenshot. Existing screenshot
requests can simultaneously crop/encode the shared raw source frame.

The first subscriber joins or starts continuous capture. The last disconnect
returns to idle unless a capture session remains. Up to eight video subscribers
are supported.
Invalid format/range/type options return `INTERNAL_ERROR`; unavailable streaming
or a subscription limit returns `SERVICE_RECOVERING`. A same-mode RK628 resume
can keep the connection open. Full recovery and service shutdown end the
stream with `SERVICE_RECOVERING`; a frame wait expiry
ends it with `TIMEOUT`. After an error envelope the server closes the connection.
A stalled send has a one-second socket timeout and closes the connection on
failure without sending another envelope after a partial message. Clients
reconnect to resume. This operation supplies JPEG/raw video over UDS; the CLI
can strip the envelopes to produce a plain MJPEG byte stream.

`render_grounding` takes `width`, `height` and `rect_count` (1–2048). The
payload starts with that many 11-byte fills: four little-endian u16 pixel
coordinates (left, top, exclusive right and bottom), then three RGB bytes.
The remaining bytes are the original JPEG. A successful response contains
the marked JPEG with unchanged dimensions. Invalid input or a busy renderer
returns `INTERNAL_ERROR`; the Agent can render locally.

### FrameMetadata

Core fields:

| Field | Description |
| --- | --- |
| `seq` | Frame sequence number |
| `capture_ts_ns` | Capture timestamp in nanoseconds |
| `width` / `height` | Resolution |
| `pixel_format` | Pixel format, e.g., `nv12` (frame_service default) or `uyvy` |
| `stride` | Row stride |
| `bytes` | Payload byte count |
| `planes` | Multi-plane metadata: offset / stride / bytes |
| `stale` | Whether frame is stale |

CLI will write the `latest-frame` payload as-is; `screenshot` will encode the frame as BMP before writing.

## Audio Service

Default socket: `/run/audio_service/audio_service.sock`

### AudioFormat

```json
{
  "sample_rate": 16000,
  "channels": 1,
  "bit_width": 16
}
```

### Operations

| op / CLI command | Description |
| --- | --- |
| `health` | Returns recording/playback session status |
| `start_recording` | Creates recording session, returns `session_id`. Optional top-level `mic_sensitivity` accepts `low`, `medium` or `high`. The Agent sends `low` by default. Omitting the field also selects `low`. Sensitivity controls gain after echo cancellation, not the ADC level. |
| `read_record_chunk` | Long-polls to read PCM chunk |
| `stop_recording` | Stops recording session |
| `start_playback` | Creates playback session, returns `session_id` |
| `write_play_chunk` | Writes PCM payload; can mark end-of-stream |
| `stop_playback` | Stops playback session |
| `get_playback_volume` | Gets logical volume `0..100` |
| `set_playback_volume` | Sets logical volume `0..100` |

### Response Status

Audio Service uses shared `AicoServiceStatus`. Recording long-poll may return `TIMEOUT` on timeout; returns `SESSION_NOT_FOUND` when session does not exist.

## Version Compatibility Recommendations

- Maintain JSON backward compatibility when adding new fields;
- Keep payload as raw binary data, do not convert to base64;
- Clients should ignore unknown fields;
- Server errors should also return valid envelope and `status`; only socket connection/read-write failures are considered transport failures.
