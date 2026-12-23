---
sidebar_position: 3
---

# Hardware Overview

For the Luckfox Pico Zero development board with a 24-to-22-pin Type-C capture
adapter, see [LT7911D wiring and driver setup](../03-hardware/lt7911d.md).

## Aico Link Board

Aico Link runs on the integrated Aico Link SCH v1 board. No external wiring or
assembly is needed: screen capture, USB input, audio, wireless, and power
management are on one board.

| Component | Role |
| --- | --- |
| Rockchip RV1106 with eMMC | Main SoC. Runs Debian, the hardware services, and the Agent. |
| RK628F HDMI receiver | Converts the target's video into four MIPI CSI lanes for `/dev/video0`. See [RK628F hardware adaptation](../03-hardware/rk628f-adaptation.md). |
| Companion MCU | Owns power, charging, the battery gauge, touch key, and wake events. See [MCU Service](../04-services/mcu-service.md). |
| AIC8800D80 module | Wi-Fi and Bluetooth (BLE). |
| Audio codec, microphone, and speaker | Voice input and playback through the [Audio Service](../04-services/audio-service.md). |

## Connection to the Target Device

The board connects to the phone or computer through one Type-C port (J3). That
port carries both the USB 2.0 device connection and the Type-C video output:

```text
Target device (iPhone / Android / PC)
          │ Type-C
          ▼
   Aico Link J3 ──┬─ Type-C video ──→ RK628F ──→ four-lane CSI ──→ RV1106 /dev/video0
                  └─ USB 2.0 device ──→ HID keyboard/pointer/control (board nodes /dev/hidgN)
                                       └─ USB ECM network: board at 192.168.42.1
```

The board's direct connection requires the target to supply video over Type-C
to the capture path and accept USB HID input through J3. A USB-C connector
alone does not guarantee video output. Lightning-port iPhones are not supported:
a Lightning-to-USB-C adapter alone cannot establish the required video and HID
path. The iPhone Air is also not supported by this connection: its
[USB-C specifications](https://support.apple.com/en-us/125092) list charging
and USB 2, but not DisplayPort video output. These limitations are specific
to the board connection; the separate
[local Agent iPhone workflow](local-agent-real-phone.md) controls an iPhone
from a computer over USB/WDA instead.

Wi-Fi provides Internet access for model calls. The USB ECM network is used for
local access to Config Web, Agent Web, and SSH; see
[USB Internet Sharing](../08-operations/usb-internet.md).

## iOS HID Prerequisites

Current firmware drives iOS with a HID touchpad. On the target iPhone, turn on
`Settings > Accessibility > Zoom` and turn off
`Settings > Accessibility > Touch > AssistiveTouch`. See
[USB HID](../04-services/usb-hid.md) for details.

## Default Device Nodes

| Capability | Default node / path | Description |
| --- | --- | --- |
| Video capture | `/dev/video0` | RK628F bridge output to the V4L2 capture device; the driver also supports TC358743 |
| HDMI subdev | Auto-detected `rk628-csi` or `tc358743` node | EDID / DV timings / HDMI sync; the exact `/dev/v4l-subdevX` index can vary |
| Keyboard HID | `/dev/hidg0` | Default keyboard device for Go Agent and example tools |
| Mouse/touch HID | `/dev/hidg1` | Go Agent uses the same HID device for mouse/touch input |
| Auxiliary control HID | `/dev/hidg2` | Android extension keys in touchscreen mode; Consumer Control media, volume, brightness, and screenshot keys in absolute mode |
| Frame socket | `/run/frame_service/frame_service.sock` | Default path for system service deployment |
| Audio socket | `/run/audio_service/audio_service.sock` | Default path for system service deployment |

The HID numbers above are the defaults when all three HID functions are linked.
The iOS profile starts without the keyboard and attaches it on demand, and
`/dev/hidgN` numbers follow the linked functions, so look them up in configfs
(`functions/hid.usbN/dev`); see [USB HID](../04-services/usb-hid.md).

When running the binary directly during development, the default frame socket is `/tmp/frame_service.sock`; after deployment with the firmware startup script, it defaults to `/run/frame_service/frame_service.sock`.
