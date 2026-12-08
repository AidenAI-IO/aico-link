---
sidebar_position: 4
---

# Frame Service: HDMI Frame Capture Service

`frame_service` is a long-running C++ service that exclusively owns `/dev/video0` and provides screenshots and video subscriptions through a Unix domain socket. It keeps the device and V4L2 MMAP buffers open. By default it pauses streaming between requests instead of continuously dequeuing frames; an `agent.toml` setting can keep STREAMON active for latency and power measurements.

## Why Frame Service is Needed

Allowing multiple processes to directly open `/dev/video0` can lead to resource conflicts and unstable states. `frame_service` centralizes video device management:

- Completes HDMI sync / EDID / DV timings / VI initialization at startup;
- Calls `VIDIOC_STREAMOFF` while idle, then requeues buffers and calls `VIDIOC_STREAMON` for each frame request;
- Keeps one latest frame while video subscribers are active; on-demand requests retain bytes only for their lifetime;
- Provides frames to consumers (Agent, CLI, HTTP examples, etc.) through a socket;
- Supports restarting the capture manager on errors.

## Default Parameters

| Parameter | Default Value | Description |
| --- | --- | --- |
| Socket (development direct run) | `/tmp/frame_service.sock` | Default value in `frame_service_main.cpp` |
| Socket (Debian service) | `/run/frame_service/frame_service.sock` | Default value in systemd configuration |
| EDID | Bridge-aware | RK628D keeps its driver-provided 1080p60 EDID; TC358743 loads `/usr/share/aico/edid/hdmi_1080p30_cta.hex` |
| Capture mode | `on_demand` | One fresh capture for each `latest_frame` / screenshot request |
| Warm-up frames | Mode-aware | `6` with persistent STREAMON; `0` when streaming restarts per request |
| Production ring usage | `0` | Health reports `ring_buffer_size=0`, `ring_buffer_used=0` |
| Pixel format | `auto` | RK628 uses NV16 capture with NV12 output. TC358743 and unidentified bridges use native NV12. |

## Startup

Development mode:

```bash
/usr/lib/aico/frame_service --socket /tmp/frame_service.sock
```

The service initializes HDMI/V4L2 once, pauses the stream, and waits for a
capture request.

Debian service:

```bash
systemctl start aico-frame.service
```

The Debian service uses the same on-demand capture lifecycle.
`FRAME_SERVICE_PIXEL_FORMAT` in `/etc/aico_frame_service.conf` accepts `auto`, `nv16-to-nv12`, `nv12`,
`nv16`, `uyvy`, or `yuyv` and defaults to `auto`. `FRAME_SERVICE_FPS` remains
accepted for configuration compatibility but is ignored in on-demand mode.

## Parameters

```text
frame_service [--socket PATH] [--device PATH] [--width N] [--height N]
              [--pixel-format FMT] [--subdev PATH|--auto-subdev] [--edid PATH]
              [--ring-size N] [--fps N] [--no-hdmi-sync]
              [--force-trigger|--no-force-trigger]
              [--warmup-frames N]
              [--keep-streamon|--pause-between-captures]
              [--allow-uniform-frames|--reject-uniform-frames]
              [--require-exact-resolution|--allow-resolution-mismatch]
```

| Parameter | Description |
| --- | --- |
| `--socket PATH` | UDS socket path |
| `--device PATH` | V4L2 capture device, defaults to `/dev/video0` |
| `--width N` / `--height N` | Required HDMI resolution, defaults to 1920x1080 |
| `--pixel-format FMT` | `auto` (default), `nv16-to-nv12`, `nv12`, `nv16`, `uyvy`, or `yuyv` |
| `--subdev PATH` | Explicit HDMI bridge subdev. The Debian service normally uses `--auto-subdev` so the bridge can appear after boot and its `/dev/v4l-subdevX` index can change. |
| `--auto-subdev` | Rediscover `rk628-csi` or `tc358743` on every capture recovery. This is the Debian service mode and keeps the IPC endpoint alive while HDMI is absent. |
| `--edid PATH` | Custom EDID hex. The Debian start helper automatically selects the 1080p30 CTA EDID for TC358743 and leaves RK628D on its 1080p60 driver EDID; an explicit path overrides this policy |
| `--force-trigger` / `--no-force-trigger` | Enable or disable one-shot startup EDID/HPD renegotiation. The Debian start helper defaults to bridge-aware `auto`: disabled for RK628D and enabled for TC358743. Before starting capture on TC358743, the helper also holds HPD low for 2 seconds and allows 5 seconds for the HDMI source to settle on 1080p30 |
| `--ring-size N` | Deprecated compatibility option; ignored by production on-demand capture |
| `--fps N` | Deprecated compatibility option; ignored by production on-demand capture |
| `--warmup-frames N` | Override frames dequeued/released before copying the response. Without an override, defaults to `6` with `--keep-streamon` and `0` with `--pause-between-captures` |
| `--keep-streamon` / `--pause-between-captures` | Keep capture STREAMON between requests, or restore the default per-request STREAMON/STREAMOFF lifecycle |
| `--allow-uniform-frames` | Accept black or single-colour frames after warm-up; this is the default because they are valid screenshots |
| `--reject-uniform-frames` | Reject all-same packed UYVY/YUYV frames after warm-up for diagnostics |
| `--no-hdmi-sync` | Skip HDMI sync helper flow |
| `--require-exact-resolution` / `--allow-resolution-mismatch` | Require or relax matching `--width/--height`; exact matching is enabled by default |

Environment variables can also be used:

```bash
export FRAME_SERVICE_SOCKET=/tmp/frame_service.sock
```

The Debian start helper leaves `FRAME_SERVICE_SUBDEV` empty by default and
discovers a subdevice whose sysfs name contains `rk628-csi` or `tc358743`.
The service creates its Unix socket before capture initialization. If the
bridge, video node, HDMI signal, EDID, or DV timings are unavailable, the
capture manager remains in `RECOVERING` and retries with a bounded backoff;
the socket and health endpoint remain available. Once a source is connected,
the manager transitions to `RUNNING` without a systemd restart. `RUNNING` is
published as soon as the source opens, not after the first frame is served:
on-demand clients gate their first `latest_frame` on this state, so a service
that waited for a capture before advancing would never receive one. Set an
explicit path in `/etc/aico_frame_service.conf` only when automatic discovery
is not suitable.

In `auto` mode, frame_service selects the format on each capture open after
identifying the HDMI bridge. TC358743 and unidentified bridges retain native
NV12 capture. On RK628, the service requests single-plane NV16 from V4L2
and delivers compact NV12 over IPC. This avoids intermittent vertical chroma misalignment
seen with persistent native NV12 capture on RV1106. The capture copy removes
row padding and samples every other interleaved UV row directly from the
mapped NV16 frame. The payload has `width * height * 3 / 2` bytes. An explicit
`nv16` requests native NV16 output, and `nv12` requests native NV12 capture.

Screenshots default to JPEG quality `20`. The RV1106 Rockit MPI VENC
hardware encoder uses 4:2:0 chroma subsampling and is the default for compact
NV12. The service copies the frame into an MMZ buffer using the vendor-calculated
horizontal and vertical alignment, synchronizes caches, and retains the channel
between requests. JPEG requests share the encoder
lock, including during background warm-up, so concurrent clients continue to
use hardware. A size change recreates the channel. Set
`FRAME_SERVICE_JPEG_ENCODER=software` in `/etc/aico_frame_service.conf` to
disable hardware encoding. Unavailable encoders and transient failures retain
software fallback and a retry cooldown. Optionally set
`FRAME_SERVICE_VENC_CHANNEL` to a preferred channel from 0 through 63; on a
channel collision the service automatically tries another channel.

Hardware encoding requires the matching Debian media modules. The vendor
assembly assumes 32-byte kernel `struct page` objects, while Debian's
`CONFIG_MEMCG` kernel uses 36 bytes. The Debian BSP build stages and rebuilds
`mpp_vcodec.ko` and `rockit.ko` with conversions compiled against the configured
kernel headers; it also disables the unused vendor internal MCU loader.
The service checks both modules' read-only `aico_page_size` parameters before
using VENC. An application-only upgrade on an older BSP logs
`venc_kernel_abi_unsupported` and uses software until the platform modules are
updated. This avoids the former `jpege_seek_bits` kernel fault and subsequent
`RK_ERR_VENC_BUF_EMPTY` timeout.

To validate a board, run `scripts/board/board_jpeg_smoke.py` on the device. It tests
a cold JPEG request, quality changes, full and cropped frames (including a
width that requires row padding), repeated channel size changes, and concurrent
raw/JPEG clients. Copy the saved JPEG samples to a host for full decoding and
image inspection. Confirm `venc_encoded` entries without `software_fallback`,
check `/proc/vcodec/enc/venc_info` for completed hardware packets, and inspect
the kernel journal for faults. Valid JPEG output alone does not prove hardware
execution.


## On-Demand Capture Lifecycle

With the default `keep_streamon = false`, service startup and each request use
the following lifecycle.

At service startup:

1. HDMI timing/EDID synchronization runs as before.
2. `/dev/video0` is opened and V4L2 buffers are requested and mapped.
3. The service immediately calls `VIDIOC_STREAMOFF` and waits without dequeuing frames.

For each `latest_frame` request:

1. The mapped buffers are queued and capture restarts with `VIDIOC_STREAMON`.
2. The camera layer discards its initial transitional frame. No additional frames are discarded in the default pause-between-captures mode.
3. One frame is copied, optionally cropped/encoded, and sent to the requester. Uniform content is accepted by default, so a black screen or single-colour page is not reported as a capture failure.
4. The service calls `VIDIOC_STREAMOFF` again.

This avoids old completed buffers after a long idle interval and removes the
continuous VI/DDR traffic caused by the previous drain loop. Requests are
serialized, so multiple clients do not race the V4L2 queue.

The Debian start helper reads the persistent setting from
`/userdata/agent/agent.toml`:

```toml
[advanced_settings.hardware.frame_service]
keep_streamon = false
```

When set to `true`, the stream remains active after initialization and requests
skip the STREAMOFF/STREAMON pair. Each request dequeues six frames before the
response: four clear the completed V4L2 MMAP queue observed on RK628D, with two
additional frames of margin. Saving a changed value in Config Web restarts
Frame Service so the new policy takes effect immediately. An explicit
`--warmup-frames` value overrides this mode-aware default for diagnostics.

## Video Streaming and Concurrent Screenshots

A `video_stream` request subscribes to consecutive frames on a dedicated UDS
connection. The first subscriber enables continuous capture; additional
subscribers share that capture worker. The worker runs the configured warm-up
once when entering streaming and keeps STREAMON active while subscribers exist.
Each subscriber selects its own output rate (1–60 FPS, default 15) and format
(`jpeg` by default, or `raw`). The requested FPS is an upper limit; source rate,
encoding, and transport can reduce the actual rate.
Encoding and socket writes count toward each subscriber's frame period; the
service does not add a full frame interval after sending or emit catch-up bursts.

On supported RV1106 boards, NV12 and RK628D `nv16-to-nv12` subscriptions use exported V4L2 DMA
buffers and RGA to copy or convert into a six-slot, VENC-aligned DMA pool. The camera buffer is
requeued immediately after the synchronous RGA operation, so subscribers cannot
hold up camera DMA. For 1080p, the visible image remains 1920x1080 while the
hardware allocation includes a virtual height of 1088. Full-frame JPEG requests
encode directly from that allocation, with one cached JPEG result per frame and
quality. DMA JPEG crops use the same persistent source layout and change only
the hardware crop rectangle; changing output dimensions does not recreate the
channel or copy cropped pixels into another allocation. Process-wide channel
ownership keeps the DMA encoder separate from the encoder for CPU-backed
screenshots, including Rockit versions that accept a second creation of an
existing channel. Raw responses and crop detection materialize compact NV12
when needed. An exact centered `minimal_width` JPEG crop resolves its geometry
from metadata and never reads raw pixels on the CPU. Wire metadata and payload
layout remain unchanged.

The DMA pool consumes about 18 MiB at 1080p and is bounded independently of the
subscriber count. Frame references keep a slot alive until its readers finish;
when all slots are occupied, capture falls back to the CPU copy path instead of
blocking the camera. Pausing capture releases the pool after outstanding readers
finish. Recovery can replace a pool without invalidating those readers. Hardware
initialization, DMA export, RGA or VENC failures also retain the compatible CPU
and software-encoding paths. Set `FRAME_SERVICE_DMA_CAPTURE=0` in the service
environment to disable DMA capture for diagnostics; selecting
`FRAME_SERVICE_JPEG_ENCODER=software` disables this path as well. Logs include
`dma_pool_ready` and periodic `venc_dma_encoded` events when it is active.

During streaming, existing `latest_frame` requests and screenshot callers use
the latest captured raw frame, with the same crop/JPEG options as before. A
`since_seq` request waits for a newer stream frame. The service retains only the
latest frame, rather than a history: `get_frame` can retrieve that sequence,
and `list_frames` exposes that one frame. A stream reader can save a JPEG
payload directly as a `.jpg` screenshot; raw frames can use the existing BMP
conversion helpers. Sequences and timestamps identify the same source frame
across video and screenshot responses.

Slow subscribers skip old frames and have independent socket send timeouts;
they do not occupy the screenshot payload send slot. At most eight video
subscriptions are accepted. Closing a subscription connection releases it.
After the last subscriber exits, the latest raw frame is released and the
configured idle policy resumes: STREAMOFF by default, or STREAMON with no
background dequeues when `keep_streamon = true`. HDMI failures terminate
subscriptions with `SERVICE_RECOVERING`; clients reconnect after recovery.
`health.active_video_streams` exposes the active count. `capture_mode` remains
`on_demand` for compatibility with existing screenshot clients.

Example: record MJPEG for ten seconds, and take a concurrent screenshot in
another terminal:

```bash
frame_service_cli --socket /run/frame_service/frame_service.sock video-stream \
  --fps 15 --quality 80 --seconds 10 --out /tmp/video.mjpg
frame_service_cli --socket /run/frame_service/frame_service.sock screenshot \
  --out /tmp/screenshot.bmp
```

Omit `--out` to write MJPEG payloads to stdout, or omit `--seconds` to run until
interrupted. A host with FFmpeg can play or remux the output, for example:
`ffplay -f mjpeg -framerate 15 /tmp/video.mjpg`. The file contains consecutive
JPEG images without a container or timestamps; UDS responses carry timestamps
and full frame metadata. See the [protocol reference](../06-protocols/service-protocols.md)
for envelope framing and options.

The C++ SDK provides a dedicated reader:

```cpp
aico::FrameVideoStream stream;
aico::VideoStreamOptions options;
options.fps = 15;
if (stream.open("/run/frame_service/frame_service.sock", options) ==
    aico::FrameServiceStatus::OK) {
    aico::FrameResult frame;
    while (stream.read_frame(&frame) == aico::FrameServiceStatus::OK) {
        // Consume frame.data; JPEG payloads can also be saved as screenshots.
    }
}
stream.close();
```

`open` connects and writes the request; `read_frame` reports subscription
rejection, capture errors, or transport failure. Serialize calls on one reader
instance. Use a separate `FrameServiceClient` for concurrent screenshots.

## Browser Video Preview

Open the Agent's `/debug#coordinate` page (also reachable through `/coordinate-debug`) and select **Open video preview**
to visit the dedicated `/video-preview` page, then select **Start video preview**.
The preview defaults to 30 FPS and JPEG quality 80. Stop playback before changing
the requested frame rate (15, 30, or 60 FPS) or quality. The preview displays
the received resolution, rendered FPS, JPEG bandwidth, and frame sequence.
These measurements include HTTP transfer and browser decoding; requested FPS
is an upper limit. Screenshot and coordinate controls remain on `/debug#coordinate`,
linked from the preview page.

The Agent bridges `GET /api/coordinate-debug/video?fps=30&quality=80` to one
Frame Service `video_stream` subscription and returns
`multipart/x-mixed-replace` JPEG frames. Each part includes `Content-Length`,
`X-Frame-Seq`, `X-Frame-Width`, `X-Frame-Height`, `X-Frame-Source-Width`,
`X-Frame-Source-Height`, and `X-Frame-Crop-{X,Y,Width,Height}`. This requires a Frame
Service build with `video_stream` support and uses the configured
`hid.frame_socket`. It previews the full HDMI frame independently of the
screenshot provider's ADB fallback and crop settings.

### Remote control from the preview

Select **Enable remote control** before starting playback. The video canvas then
accepts a single pointer: click/tap, hold for at least 500 ms to long-press, or
move to swipe. The gesture selector also offers **Double tap**, **Long press**,
and **Long press and drag**. A drag holds for 600 ms before traversing the recorded
path. All gestures run after pointer release; this is buffered interaction,
so a held pointer does not immediately press the phone. Escape, loss of pointer
capture/focus, hiding the page, reconnection, or a geometry change cancels an
unsubmitted gesture. Video playback itself continues when the page is hidden.

Control subscriptions add `control=1` to the video URL. Only these subscriptions
analyze a JPEG for the phone's activity region, at most once per second (and
immediately on source/crop size changes). They reuse the screenshot detector and
reported phone aspect ratio, leaving ordinary preview performance unchanged.
Parts include `X-Frame-Active-{X,Y,Width,Height}` in source-frame pixels, plus
`X-Frame-Touchpad-Turn` when the selected input provider is an iOS touchpad.
The browser maps CSS-scaled canvas pixels through the crop into this activity
region, excludes black bars, and converts to the MNK 0–1000 scale. Activity-region
detection can take up to a second to follow a rotation; black content without
known phone dimensions remains subject to the screenshot detector's limitations.

The page submits one bounded request to `POST /api/coordinate-debug/control`:

```json
{
  "frame_seq": "42",
  "mapping": {
    "source_width": 1920,
    "source_height": 1080,
    "active_area": {"x": 656, "y": 0, "width": 608, "height": 1080, "valid": true}
  },
  "gesture": {"operation": "click", "click": {"x": 500, "y": 500, "hold_ms": 0}}
}
```

This endpoint accepts only `click`, `double_click`, and complete `swipe`
operations. Holds are limited to two seconds, swipe movement to five seconds,
and paths to 64 points. It reuses the existing MNK dispatcher and access guard,
returns the MNK success/error response, and echoes the submitted sequence in
`X-Control-Frame-Seq`. HID input pins the supplied mapping for the entire operation
without replacing shared screenshot calibration. Touchpad input preserves its
existing direction transform and rejects a changed direction; calibrate a
landscape iPhone in coordinate debug first.

The browser permits one request at a time and never automatically retries input.
It cancels recordings when the last displayed frame is more than two seconds
old, limits recordings to five seconds, and cancels an in-flight request on stop
or after ten seconds. A canceled/failed request may already have reached the
phone; inspect the stream before repeating it. The status reports request duration
and time since the last decoded frame, not end-to-end capture latency. Slow Wi-Fi
can still delay what the viewer sees. Multi-touch, live per-pointer-move input,
and keyboard forwarding are not part of this page.

The endpoint uses the Agent's existing access controls. Closing or leaving the
page, or stopping playback, releases its subscription. Hiding the page or
switching tabs keeps playback active; browser or OS suspension can still
interrupt the connection. A slow viewer has a bounded HTTP write timeout and
its own Frame Service connection. On HDMI recovery, an ended stream, or a
temporary network/server failure, the preview keeps the last image and retries
after 0.5, 1, 2, 4, then 5 seconds until frames return. Receiving a frame resets
the delay. **Stop preview**, closing the page, or leaving it cancels both the
connection and pending retries. Invalid frames and authorization failures stop
playback with an error instead of retrying. The Agent logs interruptions with
the delivered frame count, last sequence, duration, and transport/service error.

For RK628 sources, Frame Service records `hdmi signal_snapshot` after opening
capture and before recovering from a failed frame wait. It reads only selected
status registers through Linux regmap debugfs: clock/data locks before and after
the sample, measured active dimensions and totals, raw clock count, and AVI VIC.
The last successful open snapshot is included as a comparison baseline. These
are sequential observations after the failure, not an atomic record of the
initial signal loss. AVI metadata alone does not prove valid pixel transport.
Missing, unreadable, or incompatible debugfs produces
`signal_snapshot_unavailable` and never blocks normal capture/recovery decisions.

## Resource and Power Boundary

Without video subscribers, on-demand mode removes retained production frame
copies and continuous frame dequeue/copy work. It intentionally keeps the video fd and four driver MMAP
buffers allocated so HDMI does not need full EDID/timing reinitialization on
every screenshot. The HDMI bridge itself also remains configured. Therefore:

- userspace ring-buffer memory and continuous memory bandwidth should drop;
- screenshot latency increases by stream restart, the mode-aware warm-up policy, and requested crop/encode work;
- `keep_streamon = true` removes the per-request stream restart latency but keeps capture hardware active while idle;
- total board power savings depend on whether the active RK628D/TC358743 and VI drivers gate clocks after `VIDIOC_STREAMOFF` and must be measured on hardware.

## CLI

```bash
frame_service_cli [--socket PATH] <health|latest-frame|screenshot|video-stream|list-frames|restart> [--out PATH]
```

Examples:

```bash
frame_service_cli --socket /tmp/frame_service.sock health
frame_service_cli --socket /tmp/frame_service.sock screenshot --out /tmp/screenshot.bmp
frame_service_cli --socket /tmp/frame_service.sock latest-frame --out /tmp/frame.raw
frame_service_cli --socket /tmp/frame_service.sock video-stream --fps 30 --seconds 10 --out /tmp/video.mjpeg
frame_service_cli --socket /tmp/frame_service.sock list-frames
frame_service_cli --socket /tmp/frame_service.sock restart
```

`list-frames` returns an empty list when no video subscriptions are active.
During streaming it lists the latest frame, which `get_frame` can retrieve.
Older sequences return `FRAME_NOT_FOUND`.

## Relationship with Agent

The Go Agent's `screenshot` tool accesses `frame_service` through `FrameServiceClient`. Configuration:

```toml
[advanced_settings.hardware.hid]
frame_socket = "/run/frame_service/frame_service.sock"

[advanced_settings.hardware.frame_service]
keep_streamon = false
```

When health reports `capture_mode=on_demand`, the Agent treats an old
`frame_age_ms` as expected idle state and issues `latest_frame` to trigger a
fresh capture. Buffered-mode stale-frame checks remain unchanged.

Screenshot interpretation requires the model/provider to support image input. Text-only models can call `screenshot` but cannot understand pixel content.

## Conflicts with Direct Camera Examples

`frame_service` exclusively owns `/dev/video0` while running. To run `example_camera_capture`:

```bash
systemctl stop aico-frame.service
example_camera_capture
systemctl start aico-frame.service
```
