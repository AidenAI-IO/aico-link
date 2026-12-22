---
sidebar_position: 19
---

# UI Grounding

The Agent can mark the interface components it detects on the screen, so the
model can pick a target by number and tap a measured center instead of
estimating pixels by eye.

## Setting

`[conversation_settings.agent].ui_grounding_enabled` (default `true`) controls
every screenshot the Agent takes by itself for the model. Config Web shows it
as the "Mark tappable elements automatically" (自动标注可点击元素) switch on the
Conversation & tools page. The Agent reads it
live, so a change applies to the next screenshot without a restart.

| Screenshot | Setting on | Setting off |
| --- | --- | --- |
| Attached to each user message | Grounded | Plain |
| After `touch_gesture`, `keyboard_tap`, `quick_action`, `mouse_move`, `mouse_scroll`, `enter_text`, `open_app`, `open_url` | Grounded | Plain |
| `screenshot` tool | Only with `{"grounding": true}` | Only with `{"grounding": true}` |
| `wait_for_stable_screen` | Plain | Plain |

The `screenshot` tool is a plain capture tool: it grounds only when the model
passes `grounding: true`, whatever the setting.

To inspect detection results without changing the Agent setting, open
**Debug → Coordinate** (`/debug#coordinate`), select **Grounding (numbered boxes)**,
and capture the device screen. The preview shows the numbered boxes and reports
their count. Auto-refresh and post-action screenshots use the same checkbox.
If detection fails, the preview shows the plain screenshot and the error.
Uploaded images stay in the browser and are not sent to the detector.

With grounding on, enter a **Confidence threshold** from `0` to `1`. Press
Enter to capture, or let the next refresh or action use it. Higher values
keep fewer boxes. Clear the field to use the Agent default (`0.9`). The
preview reports the count and threshold for the displayed capture.
The optional `confidence` number on `POST /api/debug/coordinate/screenshot`
and `POST /api/debug/coordinate/tap` applies only to that request. An explicit
value uses the JPEG path so the shared detector keeps its normal settings.
For direct comparisons, enter both values explicitly, including `0.9`.

Post-action `screen_changed` comparisons and detail crops use the original
image. Only the model-facing observation uses the marked image. Touch
markers are added afterward, so the detector never sees them.
On a device without the detector, the screenshots the Agent takes
by itself stay plain and carry no grounding or error; only an explicit
`screenshot` request reports that grounding is unavailable.

## Observation

For a grounded screenshot:

1. The Agent requests `latest_frame` with `format: "jpeg"` and `grounding: true`.
   On supported NV12 DMA frames, RGA crops, scales and converts the same
   source to RGB for the detector. Frame Service keeps a separate NV12 crop
   for marking, releases the capture slot and sends the resized RGB to
   `ui_grounding_helper`. No JPEG decode is needed. The Agent reserves the
   shared detector only if it is already loaded and idle. Otherwise it captures
   the original JPEG first and attempts marking on that same image. A busy
   detector never queues the screenshot behind a model load.
   If the hardware path,
   contiguous scratch allocation or helper negotiation fails, the helper
   receives the original JPEG instead.
2. The helper drops boxes that cover more than half the screen (a page or
   panel, not a control). Frame Service draws each remaining component as a colored box with its
   number just above the top-left corner (Set-of-Mark), so the tag does not
   cover the control. At the top edge of the screen the tag goes inside the
   corner. Tags scale with the screenshot size.
3. Frame Service returns both JPEGs plus pixel coordinates in one reply.
   If detection or rendering exceeds the four-second budget, it returns the
   original without marks. For final CLI observations the five-second Agent
   budget applies to marking, not delivery of the original JPEG. Parent
   cancellation and transport timeouts still apply.
   The Agent uses the marked image as the observation and adds a `grounding` field to
   the tool output. The tool's `action_output` is unchanged, and so is the
   tool result the model reads. The element list goes into the state message
   that carries the image, after its caption (for the user-message screenshot,
   after the device state lines):

```text
UI grounding: the numbered boxes in this image are these elements, with center and box in touch_gesture coordinates: {"elements":[{"id":1,"center":[500.0,260.4],"box":[62.5,231.7,961.7,289.2]}]}
```

Coordinates follow `touch_gesture`, so a center can be passed to it unchanged.
The screenshot tool reports normalized 0-1000 coordinates of the returned
screenshot (`pixel / (size - 1) × 1000`, one decimal), which is what
`touch_gesture` and the HTTP API take. When the visual coordinate protocol is
active (Anthropic models), `touch_gesture` takes screenshot pixels instead, and
the Agent converts the grounding field to the same pixels before the model
reads it. Elements are ordered by detector
score, at most 50, usually fewer. The marked image also becomes the latest screenshot for the
shell export (`$AICO_SCREENSHOT_JPEG`/`PPM`) and for coordinate checks.

The combined path supports up to 1920×1080 pixels in either orientation
(maximum side 2048, JPEG up to 4 MiB). No second model is loaded. Frame
Service `grounding_us` includes detection and marking; `inference_us` is
the NPU portion only. An older service that ignores the option returns just
the original. The Agent then uses that image for its existing helper and
`render_grounding` or local rendering, without recapturing. ADB, remote
providers and larger images keep Agent-side grounding. Plain requests,
baseline comparisons and stability probes do not request grounding.

If detection fails, the plain screenshot is returned and `grounding.error`
gives the reason, with an empty element list; the state message says grounding
failed, so the observation is never lost. For an explicit request on a host or
benchmark container without the helper and model, the error says grounding is
unavailable.

## Detector

The detector is the UI-DETR V6 student: a single-class YOLOv5 model with 960×960
input, quantized to INT8 for the RV1106 NPU. It finds "interface components"
only. It does not read text or classify controls, and it can miss a control or
box one control several times, so the model still chooses the target by reading
the image. The model, anchors, and provenance are in
[`assets/business/models/ui-detr/`](../../assets/business/models/ui-detr/README.md).

Both paths center the resized content in a 960×960 tensor padded with 114.
RGA samples NV12 before JPEG compression, so scores and detections may
differ from the JPEG path's half-pixel bilinear resize. Both paths use the
same coordinate transform, score equal to objectness times class
probability, NMS on normalized source coordinates, at most 50 boxes. The runner
was tuned for recall (confidence 0, NMS IoU 0.8), which leaves several
near-identical boxes on one control. The Agent passes `--confidence 0.9
--nms-iou 0.5` to discard boxes with scores below 0.9 and suppress duplicates.
Some controls may go unmarked.

## Helper process

`/usr/lib/aico/ui_grounding_helper` loads the model with the private RKNN Mini
Runtime 2.5.0 in `/usr/lib/aico/models/ui-detr/`, because the model was compiled
with Toolkit2 2.5.0. The static 2.3.2 runtime used by the audio helpers is not
involved.

While the UI Grounding setting is on, the model stays resident: the Agent
loads the helper when it starts or when the setting is turned on, ahead of the
first request, and keeps it with no idle exit. A protocol error or failed
inference stops the helper, and the Agent loads it again in the background.
Turning the setting off stops the helper and releases its roughly 40 MB of
CMA. With the setting off, an explicit `screenshot` grounding request starts
the helper on demand, and it exits after two minutes without a request.

### Model load and memory compaction

The NPU buffers come from CMA, which has room for them, but the kernel also
needs one physically contiguous order-4 (64 KB) block of ordinary memory to
track them. On a board with a few MB of free memory that block is often
missing: `rknn_init` then fails with `-1`, the kernel logs
`page allocation failure: order:4` and `RKNPU: dmabuf alloc failed`, and
retrying alone does not help. The helper therefore compacts memory
(`/proc/sys/vm/compact_memory`, which needs root, as the Agent runs) after a
failed load and retries, up to three attempts. On the board, three plain
retries failed and the first load after compaction succeeded.

Protocol (stdin binary, little-endian; stdout text lines):

| Request | Response |
| --- | --- |
| startup (`--confidence C --nms-iou T`, both 0 to 1, default 0 and 0.8) | `READY <model_width> <model_height> [CONFIDENCE] [SHARED] JPEG` |
| `'C'` float32 confidence followed by one `'J'` or `'D'` request | Same response as the prefixed request; requires `CONFIDENCE` |
| `'J'` u32 width, u32 height, u32 length, JPEG bytes | Same response as `'D'` |
| `'D'` u32 width, u32 height, RGB888 bytes | `OK <n> <inference_ms>`, then `n` lines `<x1> <y1> <x2> <y2> <score>` in source pixels |
| `'Q'` | exit |
| any failure | `ERR <message>` |

On Linux the packaged Agent enables `AICO_GROUNDING_SHARE=1`. `SHARED`
indicates that the same helper also accepts Frame Service requests over
the abstract Unix socket `aico.ui-grounding.v1`. Both endpoints verify
the peer UID. The Agent still manages model residency and shutdown.
Only this socket accepts `R`: the helper acknowledges with `R` before
Frame Service sends the original crop width, height and byte length as
three little-endian uint32 values, then packed RGB888 without padding.
Older helpers close on `R`; Frame Service reconnects with `J` before sending
pixels. Only stdin accepts the `C` prefix. If the helper does not advertise
`CONFIDENCE`, custom thresholds return a plain image with a grounding error.

Check the helper and model on a device:

```bash
/usr/lib/aico/ui_grounding_helper --runtime /usr/lib/aico/models/ui-detr/librknnmrt.so \
  --model /usr/lib/aico/models/ui-detr/model.rknn \
  --anchors /usr/lib/aico/models/ui-detr/RK_anchors.txt --self-test
```

The self-test runs one blank page through the NPU and prints the `OK` response.

## Cost

Source measurements on an RV1106G3 show a steady-state median of 666 ms and a
P95 of 816 ms per screenshot, excluding initialization (median 233 ms) and image
decoding. With the setting on, every user message and every input, text-entry
and launch action pays this once. Turn the setting off to save that time; the
model can still ask for grounding with the `screenshot` tool. The system
prompt's role rules tell the model to tap a
numbered element's center, unchanged, when one box covers the target.
