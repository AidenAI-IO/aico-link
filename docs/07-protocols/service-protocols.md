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
| `latest_frame` | Captures one fresh frame when idle; shares the latest frame during video streaming |
| `video_stream` | Subscribes to raw/JPEG/H.264/H.265 frames on a dedicated connection |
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

The production service reports `capture_mode: "on_demand"` and
`ring_buffer_size: 0`, `ring_buffer_used: 0` in `health`. `since_seq` remains
accepted for protocol compatibility, but every successful `latest_frame`
request outside video streaming receives a newly assigned sequence number and
triggers a fresh capture. Concurrent on-demand captures are serialized. During
streaming, `latest_frame` shares the latest raw frame and its sequence; with
`since_seq`, it waits for a newer stream frame. `health.active_video_streams`
reports the active subscriber count. The ring fields stay zero: only the latest
stream frame is retained, and it is released after the last subscriber exits.

### Video Subscription

Send one request using the common envelope, then read consecutive response
messages from the same connection. The first response is a frame or an error;
there is no separate acknowledgement. Use separate connections for other
operations, and close the stream connection to unsubscribe.

```json
{"type":"request","method":"video_stream","format":"jpeg","fps":15,"quality":80,"timeout_ms":4000,"since_seq":"0","crop_black":false}
```

| Option | Default | Meaning |
| --- | --- | --- |
| `format` | `jpeg` | `jpeg`, `raw`, `h264`, or `h265` |
| `fps` | `15` | Integer output rate limit, 1–60 (1–30 for H.264/H.265); slow consumers skip source frames before encoding |
| `quality` | `80` | Integer JPEG quality, 1–100 |
| `bitrate` | `4000000` | H.264/H.265 target bits per second, integer 128000–20000000 |
| `timeout_ms` | `4000` | Integer frame wait budget, 1–60000 ms, excluding deliberate FPS pacing |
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
`active_y`, `active_width`, and `active_height` describe the luma bounds from that
same source frame, and are omitted when bounds cannot be established. JPEG screenshots remain
available from the same raw source during either encoding mode. The browser preview
prefers H.265 Main over WebRTC and falls back to H.264 Baseline when HEVC
cannot be negotiated or decoded; MJPEG fallback remains disabled.

JPEG responses contain one complete JPEG per envelope. Raw responses retain the
capture pixel format, stride, and plane metadata. Sequences may have gaps when
frames are skipped. Different subscribers share the source sequence space.
A JPEG frame's bytes may be saved directly as a screenshot. Existing screenshot
requests can simultaneously crop/encode the shared raw source frame.

The first subscriber starts continuous capture, and the last disconnect restores
the configured on-demand idle policy. Up to eight subscribers are supported.
Invalid format/range/type options return `INTERNAL_ERROR`; unavailable streaming
or a subscription limit returns `SERVICE_RECOVERING`. Capture recovery and
service shutdown end the stream with `SERVICE_RECOVERING`; a frame wait expiry
ends it with `TIMEOUT`. After an error envelope the server closes the connection.
A stalled send has a one-second socket timeout and closes the connection on
failure without sending another envelope after a partial message. Clients
reconnect to resume. This operation supplies JPEG/raw video over UDS; the CLI
can strip the envelopes to produce a plain MJPEG byte stream.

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
