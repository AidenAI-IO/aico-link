---
sidebar_position: 4
---

# Frame Service: HDMI Frame Capture Service

`frame_service` is a long-running C++ service that exclusively owns `/dev/video0` and provides screenshots and video subscriptions through a Unix domain socket. It keeps the device and V4L2 MMAP buffers open. Capture runs continuously during a User Agent session or video subscription and pauses between standalone requests otherwise.

## Why Frame Service is Needed

Allowing multiple processes to directly open `/dev/video0` can lead to resource conflicts and unstable states. `frame_service` centralizes video device management:

- Defers HDMI sync, EDID, DV timings and VI initialization until capture is requested;
- Calls `VIDIOC_STREAMOFF` while idle and `VIDIOC_STREAMON` when capture resumes;
- Keeps one latest frame during continuous capture; standalone requests retain bytes only for their lifetime;
- Provides frames to consumers (Agent, CLI, HTTP examples, etc.) through a socket;
- Supports restarting the capture manager on errors.

## Default Parameters

| Parameter | Default Value | Description |
| --- | --- | --- |
| Socket (development direct run) | `/tmp/frame_service.sock` | Default value in `frame_service_main.cpp` |
| Socket (Debian service) | `/run/frame_service/frame_service.sock` | Default value in systemd configuration |
| EDID | Bridge-aware | RK628 uses the [selected input mode](../03-hardware/rk628f-adaptation.md#persistent-input-mode) (default 1080p60); TC358743 uses 1080p30 |
| Capture mode | `on_demand` | Sessions and video subscribers share continuous capture |
| Warm-up frames | `0` | Additional frames to discard after STREAMON |
| Production ring usage | `0` | Health reports `ring_buffer_size=0`, `ring_buffer_used=0` |
| Pixel format | `auto` | RK628 uses NV16 capture with NV12 output. TC358743 and unidentified bridges use native NV12. |

## Startup

Development mode:

```bash
/usr/lib/aico/frame_service --socket /tmp/frame_service.sock
```

The service waits for capture demand before opening HDMI/V4L2.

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
| `--edid PATH` | Override the bridge's default profile with a custom EDID hex file |
| `--force-trigger` / `--no-force-trigger` | Force or skip an extra initial renegotiation when RK628 already advertises the selected profile. Neither option prevents restoring EDID after `STREAMOFF`. |
| `--ring-size N` | Deprecated compatibility option; ignored by production on-demand capture |
| `--fps N` | Deprecated compatibility option; ignored by production on-demand capture |
| `--warmup-frames N` | Discard N additional frames after starting capture, not before every screenshot in a session |
| `--allow-uniform-frames` | Accept black or single-colour frames after warm-up; this is the default because they are valid screenshots |
| `--reject-uniform-frames` | Reject all-same packed UYVY/YUYV frames after warm-up for diagnostics |
| `--no-hdmi-sync` | Leave EDID and HDMI timings under external control |
| `--require-exact-resolution` / `--allow-resolution-mismatch` | Require or relax matching `--width/--height`; exact matching is enabled by default |

Environment variables can also be used:

```bash
export FRAME_SERVICE_SOCKET=/tmp/frame_service.sock
```

The Debian start helper leaves `FRAME_SERVICE_SUBDEV` empty by default and
discovers a subdevice whose sysfs name contains `rk628-csi` or `tc358743`.
The socket reports `RUNNING` when it can accept on-demand requests, even
before the first HDMI open. This is not proof of signal lock. Health probes
and idle restarts never initiate capture. A failed one-shot request does not
schedule further opens. During a capture session the worker retries a failed
open with bounded backoff until a frame arrives or the session ends. Set an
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
NV12. For CPU-backed frames the service copies into an MMZ buffer using the vendor-calculated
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

Outside a User Agent session or video subscription, capture works as follows.

At startup the capture worker sleeps. The Agent no longer takes a startup
screenshot. If a touchscreen action needs a mapping before any screenshot,
the tool obtains one immediately before the action.

The Web Inspector polls only Phone Bridge status. **Play and control device**
expands the black card and starts a WebRTC video subscription with synchronized
pointer controls. While a GUI worker owns the device, video continues with an
**Agent in control · View only** watermark. The viewer disconnects input and
hides navigation until a fresh frame indicates the device is available again.
The server also checks device ownership before accepting a gesture.
Shrink, Escape, hiding the tab or leaving the page closes the
subscription and releases remote input. Returning does not restart playback.
The standalone `/video-preview` page has its own playback controls.

Frame Service does not write EDID at startup. The bridge driver may already
advertise a boot profile. Before `STREAMON`, the worker acquires the video
device lock, prepares EDID and waits for timing lock without rewriting EDID
on each probe. After `STREAMOFF` it clears EDID on the same subdevice (pad 0,
zero blocks). It also clears EDID if startup fails or demand ends during
negotiation. If clearing fails, the worker keeps the video lock and retries
cleanup before reopening, even if no clients remain. Shutdown retries are
bounded. Sessions and video subscribers share one negotiation while capture
stays active.

On resume after renegotiating a known good RK628 input, two snapshots 30 ms apart with
no locks, measured dimensions or clock skip the potentially blocking
`STREAMON` and enter normal recovery. Missing diagnostics or partially
locked inputs do not block resume. This is not a kernel ioctl timeout.

For each `latest_frame` request:

1. The service prepares EDID and synchronizes HDMI. It reuses mapped buffers when the resolution is unchanged and calls `VIDIOC_STREAMON`.
2. The camera layer discards its initial transitional frame.
3. The service copies one frame, calls `VIDIOC_STREAMOFF` and clears EDID.
4. The service optionally crops/encodes the frame and sends it. A black screen or single-colour page is valid.

This avoids old completed buffers after a long idle interval and removes the
continuous VI/DDR traffic caused by the previous drain loop. Requests are
serialized, so multiple clients do not race the V4L2 queue.

The User Agent opens a dedicated UDS connection with
`{"type":"request","method":"capture_session"}` for a conversation, including
across realtime provider rotations. A standalone Classic turn holds it for
that turn. GUI workers do not extend the session. `OK` confirms admission, not
HDMI readiness. No video is sent on this connection. Closing it, including on
Agent exit, releases the session. The Agent reconnects if Frame Service restarts.

The capture worker continuously dequeues frames and primes the DMA JPEG encoder
on supported boards. Agent `latest_frame` requests set `fresh: true` to wait for
a new sequence with a capture timestamp at or after the request (sequence only
if the driver supplies no timestamp). `capture_response_completed.total_ms`
measures the request through the socket write; `capture_elapsed_ms` stops
before crop, encoding and delivery. For detailed timing, match the completion
event by `request_id`. `total_us` includes frame wait and delivery. The other
microsecond fields measure `frame_wait_us`, `dma_sync_us`, `raw_copy_us`,
`crop_us`, `encoder_lock_us`, `encoder_config_us`, `encoder_send_us`,
`encoder_wait_us`, `jpeg_copy_us`, `grounding_us` and `socket_write_us`.
For opted-in [UI grounding](../05-agent/ui-grounding.md), `total_us` includes
detection and marking; compare plain and grounded screenshots separately.
`progress_us` measures progress sampling. `grounding_us` includes `detector_us`
(including `inference_us`) and `render_us`. Subtract `inference_us` from
`grounding_us` on successful detections to measure non-inference latency.
`rga_us` measures the hardware resize attempt, including any allocation and
row packing. `rga_rgb=1` means Frame Service prepared RGB; `rga_reused=1`
means it reused the destination buffer and imported handle, not the pixels.
Check the helper's
`grounding_timing` for the actual `input` (`rga_rgb` or `jpeg`), decode,
resize/padding, inference and postprocessing. On the RGB path `resize_ms`
measures tensor preparation, not the RGA operation.
The individual stages do not include
all scheduling and metadata overhead. The encoder fields describe DMA JPEG
work only. `dma=1` describes the source; check `dma_jpeg=1` and
`raw_copy_us=0` to verify direct JPEG output without a full-frame CPU copy.

## Video Streaming and Concurrent Screenshots

A `video_stream` request subscribes to consecutive frames on a dedicated UDS
connection. The first subscriber enables continuous capture; additional
subscribers share that capture worker. The worker runs the configured warm-up
once when entering streaming and keeps STREAMON active while subscribers exist.
Each subscriber selects its own output rate (1–60 FPS, default 15) and format
(`jpeg` by default, `raw`, or hardware `h264`/`h265`). H.264 and H.265 accept 1–30 FPS and
`bitrate` in bits per second (128000–20000000, default 4000000), requires the
NV12 DMA path, and reject cropping. Each H.264/H.265 envelope contains a complete
Annex B access unit. A half-second GOP bounds recovery after packet loss;
H.264 Baseline and H.265 Main use no B frames to limit encoder reordering. The requested FPS is an upper limit; source rate,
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
existing channel. Automatic JPEG crops inspect the current DMA luma plane
using its physical row stride, without copying full NV12. Cache synchronization
is shared only by readers of the same immutable image. Dark or ambiguous
screens retain the full orientation comparison. Raw pixel responses and
software fallback can still materialize compact NV12.
An exact centered `minimal_width` JPEG crop resolves its geometry
from metadata and never reads raw pixels on the CPU. Wire metadata and payload
layout remain unchanged.

The first grounded resize reserves one separate contiguous RGB buffer per DMA
pool (about 1.23 MiB for a 498×1080 crop, at most 2.64 MiB for the 960×960
detector). Each resize writes fresh pixels. A larger layout replaces the
allocation; a failed resize discards it and falls back to JPEG. The buffer
is released with the pool, so a continuing video stream can keep it resident.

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
After the last video subscriber and User Agent session exit, the latest raw
frame is released and capture returns to STREAMOFF. During an established
RK628 stream, a read timeout invalidates the last frame. After STREAMOFF,
the worker checks the receiver timing before clearing EDID. If the timing
matches, it tries one renegotiation and resume. Video clients can stay connected within
their frame timeout. A changed mode, unavailable diagnostics or failed retry
requires a full reopen. Full recovery terminates video subscriptions with
`SERVICE_RECOVERING`; clients reconnect after recovery. Fresh screenshot
requests can wait through recovery up to their existing deadline while a
capture session is active. `health.active_video_streams` and
`health.active_capture_sessions` report independent counts. `capture_mode` remains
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
and full frame metadata. See the [protocol reference](../07-protocols/service-protocols.md)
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
The preview defaults to 30 FPS and 4 Mbps, preferring H.265 Main when the
browser advertises a compatible WebRTC decoder and otherwise using H.264 Baseline. Stop playback before
changing frame rate (15 or 30 FPS) or bitrate (1, 2, 4, 6, or 8 Mbps). It uses
the browser's native video decoder and displays resolution, decoded FPS,
received RTP bitrate, and frame sequence. Requested FPS and bitrate are encoder
settings, not guaranteed received performance. Static content may use much less
than the configured bitrate.

The page opens a same-origin WebSocket at
`/api/coordinate-debug/video?fps=30&bitrate=4000000&codec=h265`. The browser
selects `codec=h265` or `codec=h264` after checking receiver capabilities;
omitting `codec` retains H.264 for existing signaling clients. The first client message is
a WebRTC SDP offer; the server replies with its SDP answer after gathering host
ICE candidates. Each attempt negotiates only the selected codec. Media travels over encrypted WebRTC
UDP, and the signaling socket owns the capture subscription: closing the page
or losing signaling releases media and encoder resources. Two simultaneous
browser previews are allowed. If H.265 negotiation or encoder initialization fails,
or the connected H.265 session produces no decoded frames within 20 seconds,
the browser releases that session and tries H.264. Decoder errors also trigger
this fallback. The selected codec remains fixed during transport reconnects.
Starting a new preview tries H.265 again. MJPEG fallback stays disabled.
Non-WebSocket requests to this endpoint receive HTTP 426. Native H.265 or H.264
WebRTC support and UDP connectivity
between browser and board, plus NV12 DMA capture on the board, are required.
`FRAME_SERVICE_DMA_CAPTURE=0` or `FRAME_SERVICE_JPEG_ENCODER=software` disables
that DMA path and prevents this encoded preview from starting; this LAN preview configures no STUN or
TURN servers. The screenshot APIs and the raw/JPEG UDS subscriptions remain
available independently.

An ordered WebRTC data channel named `video-metadata` carries frame geometry,
source sequence and RTP timestamp. The browser matches each entry with
`requestVideoFrameCallback().rtpTimestamp` before enabling pointer mapping;
up to 150 ms of metadata scheduling jitter retains the last verified mapping
when video dimensions agree. A size change or longer metadata interruption
disables control and cancels a held pointer. The metadata queue
is bounded. Browsers lacking frame timestamps can view video with control off.

### Remote control from the preview

Pinch with two fingers on a desktop trackpad while the cursor is over the phone
image to zoom around that point. Ordinary two-finger scrolling is unchanged.
Chrome/Edge trackpad pinches and Safari gesture events use the same real
two-contact path as the mouse modifier. Trackpad inactivity lifts both contacts
automatically; Safari also ends them on gesture end.

Alternatively, place the cursor at the intended zoom center, hold **Option** on
macOS (**Alt** on Windows/Linux), then drag with the left mouse button. Pressing
the modifier locks the center at the current cursor location, shown by a yellow
marker. If the cursor enters the video while Option/Alt is already held, its
first valid position establishes the center; without a previous hover, mouse
DOWN establishes it. Two finger markers move symmetrically around that fixed
point. Starting at the center supplies an initial separation so the fingers do
not overlap. Contact positions stay inside the phone without moving the center;
start slightly inside a corner to leave room for two contacts. Hovering or
pressing the modifier alone sends no touch input. Release
the mouse or Option/Alt to lift both fingers. Modifier release never converts
the remaining mouse hold into a single-finger drag. Existing single/double
click, right-click and drag behavior is unchanged.

The control WebSocket advertises `pinch: true` when supported and accepts
`pinch_down`, `pinch_move`, and `pinch_up` with exactly two `points: [{x,y},{x,y}]`
in normalized 0–1000 coordinates. Events retain `frame_seq`, `mapping`, and
`elapsed_ms`; DOWN also uses `button: "left"`. Both contacts share the input
ownership gate, pinned frame geometry, 30-second hold limit and disconnect
cleanup used by single-pointer input. No single-contact fallback is injected
when two-finger input is unavailable.

Android HID requires the updated `aico-usb-gadget` two-contact touchscreen
report descriptor (13 bytes: two six-byte contacts followed by contact count).
After installing the helper, reboot the board so the phone reads the new
descriptor; this temporarily disconnects USB services. The gadget helper
explicitly rejects hot restart, so do not unbind/recreate it to apply this change. The Agent detects
the bound descriptor and keeps legacy six-byte single-contact producers working.
An older gadget descriptor continues supporting single-pointer input and
advertises no pinch support. The existing iOS touchpad descriptor already
supports two contacts, including the calibrated landscape rotation. ADB pinch
requires a writable Protocol B touchscreen with at least two slots; ordinary
`input motionevent` cannot substitute for genuine multitouch. Absolute mouse
profiles do not support two-finger touch.


Select **Enable remote control** before starting playback. The video element forwards
`pointer_down`, `pointer_move`, and `pointer_up` while you click, hold, or drag;
there is no gesture selector. A double-click sends exactly two down/up pairs.
Browser `click` and `dblclick` events do not generate additional input. The
absolute-mouse HID profile preserves left, right, and middle buttons. Android
HID touchscreen, iOS HID touchpad, and ADB touchscreen input have no native
secondary button: right-click becomes a contact held for at least 600 ms, and
middle-button input is rejected. For touch dragging, hold until the phone
activates its long-press behavior before moving, as with a finger.

Android shows **Back**, **Home**, and **App switcher** buttons; iOS shows **Home**
and **App switcher**. These reuse the configured quick-action bindings and run
without a post-action screenshot. The live stream supplies visual feedback.

Control subscriptions add `control=1` to the video URL. For each H.264/H.265
subscription, Frame Service samples NV12 luma on the first encoded frame and
then on the first frame at least 200 ms after each sample (up to 5 Hz).
It samples immediately after capture resumes or the source dimensions change.
Intervening frames reuse the last result, so pointer mapping can lag a phone
rotation until the next sample. Reused bounds do not change the shared iOS
touchpad orientation. The video frame rate is unchanged.

Each frame's RTP timestamp links it to `X-Frame-Active-{X,Y,Width,Height}`
headers in source pixels, plus `X-Frame-Touchpad-Turn` for an iOS touchpad.
No periodic JPEG stream is needed. The browser maps CSS-scaled video pixels
through the crop into this active region, excludes black bars, and converts
to the MNK 0–1000 scale. If a sample cannot establish bounds, for example
on a fully black image, frames omit the active rectangle and pointer control
pauses until a sample succeeds.
Near-black edges can still confuse the luma detector.

The page opens a same-origin WebSocket at
`/api/coordinate-debug/control/ws`. The server's `ready` response reports the
configured device platform, navigation actions, live-input availability, and
right-click mode. HID and ADB implement live input; HTTP-backed MNK providers
do not currently support this connection-owned protocol. Each input carries an
increasing `id`, and the server acknowledges it after processing:

```json
{
  "id": 1,
  "type": "pointer_down",
  "frame_seq": "42",
  "mapping": {
    "source_width": 1920,
    "source_height": 1080,
    "active_area": {"x": 656, "y": 0, "width": 608, "height": 1080, "valid": true}
  },
  "x": 500,
  "y": 500,
  "button": "left",
  "elapsed_ms": 0
}
```

Move and up messages carry the same mapping, their current `x`/`y`, and
`elapsed_ms` since the browser press (0–30000). The server preserves at least
that contact duration if transitions queue behind earlier input. Both axes
must be present; explicit zero is valid. Network delays can extend a hold.

`pointer_cancel` releases the connection's contact. A `navigation` message
carries the frame mapping and an `action` (`back`, `home`, or `app_switch`).
The server accepts at most 4 KiB per message, rejects invalid coordinates and
out-of-order IDs, pins mapping throughout a contact, and rejects a changed
touchpad direction. Calibrate a landscape iPhone in coordinate debug first.
The older `POST /api/coordinate-debug/control` endpoint remains available for
bounded complete gestures, but the preview no longer uses it.

### Keyboard input

Keyboard input works in the standalone preview and the Inspector's live device
screen. Enable remote control and click the phone image to give the video
keyboard focus, then type into the field selected on the phone. Tab can also
focus the video. Typing in the local chat composer or another page control
does not send input to the device. A visible outline identifies keyboard focus.
The compact toolbar keeps playback settings and control status above the video;
click the info icon beside the page title for mouse, zoom, and keyboard help.

Printable ASCII characters preserve their case and punctuation through the
configured keyboard layout. Characters that the layout cannot type, such as
`^` on QWERTZ, are rejected with an error. Enter, Tab/Shift+Tab, Backspace,
Delete, arrows, Home/End, Page Up/Down, Insert, F1–F12 and modifier chords use
the existing MNK keyboard backend. Repeated keydown events generate repeated complete taps;
there is no persistent modifier or key-down state. Escape stays local, removes
keyboard focus from the video, and releases control (or closes the Inspector
preview). Reconnecting does not restore keyboard focus. Browser and operating
system shortcuts can take precedence over the page.

Ctrl/Cmd+V, Ctrl/Cmd+Shift+V, and Shift+Insert stay local for browser paste.
When the browser emits a paste event, the preview sends its clipboard's plain
text, up to 128 ASCII characters per paste, including newline and tab.
CRLF/CR is normalized to newline before delivery. The browser validates the
whole paste's length and characters before splitting it into batches of up to
16 characters. The backend checks each batch
against the configured layout, so earlier batches may be typed before a later
batch is rejected. Check the phone after a failed paste before retrying to avoid
duplicating text. Unicode and local IME composition are not forwarded; use an
English keyboard in the browser and the phone's input method for Chinese and
other non-ASCII text. Input never focuses, clears, submits, or verifies a field
automatically.

The same control WebSocket advertises `keyboard` and `keyboard_text` in `ready`.
`keyboard_tap` carries `keys` (one standard key plus optional `ctrl`, `alt`,
`shift`, `meta`), while `keyboard_text` carries `text` (1–16 ASCII characters).
Both carry `frame_seq` and `mapping` and use the existing ordered acknowledgement
queue. Adjacent unsent text is combined into batches of up to 16 characters;
editing keys and shortcuts keep their order between batches. Paste is split
into the same bounded text messages.

On iOS touchpad hardware, a typing burst reuses one USB keyboard attachment and
retains the runtime input gate, configuration lock, and device permission. The
keyboard detaches after 1.2 seconds without typing, on video blur, before
navigation or a pointer press, and on disconnect or input failure. This avoids
USB attach/detach cycles for each character while still returning the software
keyboard after typing stops. Other backends release permission after each
operation. Keyboard input is rejected while a pointer contact is held or a
worker owns the device. A stale frame, hidden/unfocused window, playback stop, or lost
connection stops input and discards queued keys instead of replaying them.

### Input queue and lifecycle

The browser keeps one input event awaiting acknowledgement and at most 16 queued
events. Heartbeat acknowledgements use a separate slot and do not block input.
Consecutive unsent moves are coalesced, and adjacent text is batched;
down/up transitions and editing keys are preserved. Navigation buttons remain
available while earlier actions await acknowledgement, so repeated clicks
queue in order without disabled-state flicker. Successful acknowledgements
keep a stable control status instead of rewriting it for every event.
Moving focus from the video to phone navigation keeps pending input ordered
before the navigation action. Leaving these remote controls for a local page
control cancels pending keyboard input.
Final release includes the last coordinate even outside the canvas.
Input is never replayed after failure or reconnection. Slow networks reduce the
rate of delivered moves and may change the phone's double-click recognition;
the displayed stream remains the source of truth for the operation's outcome.

A contact owns the runtime input gate and configuration read lock until release,
so another preview connection or agent run cannot take it over. Idle connections
do not hold these locks. A failed release remains owned by the runtime, which
retries when the device becomes writable. A new contact attempts cleanup first
and is rejected if cleanup still fails; submit a fresh contact after recovery,
as input is not queued for replay. Active contacts retain the configuration read
lock; disconnected recovery keeps the original provider pinned across reloads.
Raw ADB reports use the verified open input-device file; replacing its event
node cannot redirect an old contact to a new touchscreen. Descriptor ranges
are refreshed when that device instance changes.

Escape, lost pointer capture/focus, a hidden page,
stale frames (over two seconds), geometry changes, stopping playback, or a
connection failure cancels control. Video playback continues while hidden.
The server releases held input on disconnect, after 15 seconds without messages,
or after a 30-second hold. The client sends a heartbeat every two seconds and
closes control after a five-second acknowledgement timeout. The server continues
reading during scheduled input, so closing control cancels any pending wait
before independent release cleanup. Device writes may
already have taken effect when an error occurs; inspect the stream before
repeating the action.

The endpoint uses the Agent's existing access controls. Before each WebSocket
attempt the browser sends a bounded, uncached `HEAD` request to the same video
endpoint, so HTTP 401/403 stops playback even though the browser hides a rejected
WebSocket upgrade's status. The FPS display measures presented frames; decoder
counts are used separately to detect startup failures. Closing or leaving the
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
capture and before recovering from a failed frame wait. With a valid baseline
the DMA path also samples a `stream_gap` after a 120 ms wait, before the
500 ms timeout. `stream_rearm` reports the post-stop timing check. It reads only selected
status registers through Linux regmap debugfs: clock/data locks before and after
the sample, measured active dimensions and totals, raw clock count, and AVI VIC.
The last successful open snapshot is included as a comparison baseline. These
are sequential observations after the failure, not an atomic record of the
initial signal loss. AVI metadata alone does not prove valid pixel transport.
Missing, unreadable, or incompatible debugfs produces
`signal_snapshot_unavailable` and falls back to normal full recovery.

## Resource and Power Boundary

Frame Service initializes the process-wide Rockit SYS runtime lazily on the
first successful media acquisition. It keeps that runtime until process exit,
even when video was the only client. Calling `RK_MPI_SYS_Exit` on the last
disconnect can block indefinitely joining Rockit's log monitor. This policy
does not keep a video encoder, the DMA pool or HDMI streaming alive. Other
SDK processes still release SYS on the last reference.

`health.state` becomes `STALLED` after 15 seconds without progress in a
capture operation, including pause or close after the last disconnect.
Idle waits and recovery backoff do not count. At 30 seconds the process
exits unsuccessfully without joining the blocked worker. On Debian,
`aico-frame.service` restarts it; subscriptions must reconnect. A long
`frame_age_ms` alone is normal when idle and never triggers a restart.

Without sessions or video subscribers, on-demand mode removes retained production frame
copies and continuous frame dequeue/copy work. It keeps the video fd and four
driver MMAP buffers allocated, but withdraws EDID while idle. Therefore:

- userspace ring-buffer memory and continuous memory bandwidth should drop;
- standalone screenshot latency includes HDMI renegotiation, stream restart and requested crop/encode work;
- continuous capture avoids per-request restarts but uses memory and bandwidth throughout the session;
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

`list-frames` returns an empty list outside continuous capture.
During streaming it lists the latest frame, which `get_frame` can retrieve.
Older sequences return `FRAME_NOT_FOUND`.

## Relationship with Agent

The Go Agent's `screenshot` tool accesses `frame_service` through `FrameServiceClient`. Configuration:

```toml
[advanced_settings.hardware.hid]
frame_socket = "/run/frame_service/frame_service.sock"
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
