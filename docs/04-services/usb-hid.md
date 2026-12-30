---
sidebar_position: 7
---

# Connection modes and Bluetooth HID

In Aico App open **My Aico → Connection mode and wireless setup**. The
selection controls where the Agent, Debug, and Video Preview get a screen.
Both modes send keyboard, touch, and media reports through the
[BLE service](ble-service.md). USB exposes networking only. After updating
the firmware, reboot the board and pair Bluetooth before testing input.

| Mode | Screen | App connection |
| --- | --- | --- |
| Wired (default) | HDMI via frame_service | USB ECM or RNDIS |
| Wireless, iPhone | ScreenCaptureKit on iOS 27+, ReplayKit on older supported iPhones, or AirPlay | Authenticated Wi-Fi |
| Wireless, Android | MediaProjection or wireless ADB | Authenticated Wi-Fi |

## Set up a phone

For a phone without USB, connect a computer to the board over USB. Open
`http://192.168.42.1`, configure Wi-Fi and the phone type, set a device password
and enable **LAN access**. On the same Wi-Fi, open wireless settings from
onboarding or My Aico in Aico App. Select a discovered board or enter the
Wi-Fi IP shown on the computer. Compare the verification codes on both
screens before entering the device password. No ID entry is required. Select wireless mode in the App and approve screen sharing
on the phone. Pair Bluetooth for input. The computer can be disconnected
once the board has another power supply.

For setup with a USB-capable phone, follow these steps.

1. Connect USB and keep the board powered throughout setup. Match the device
   type to the phone and reboot if prompted. The BLE service reads
   `basic_settings.device.device_type` at startup. If the phone retained an
   earlier Bluetooth profile, remove the old pairing on both sides and pair again.
2. Tap **Bluetooth HID** to open the pairing window. Confirm the system pairing
   request. Check **Ready** before trying input. On iPhone turn on
   **Accessibility → Zoom**, leave it at 1× and turn off AssistiveTouch.
   A connected hardware keyboard may hide the software keyboard.
3. Tap **Board Wi-Fi** and join the same local network as the phone. Either a
   single trusted Bluetooth bond or a global-unicast Wi-Fi IPv4 address (including private LAN addresses) unlocks
   **Wireless mode**. Bluetooth alone cannot carry screen data.
4. Select **Wireless mode**. Enable LAN access and set a device password if
   needed. This also affects the terminal and SSH. Tap **Connect and remember
   this board** while USB is attached. After Wi-Fi verification, USB is optional
   if another power supply is available.
5. Select **Share entire screen** and approve the OS prompt. For ReplayKit
   tap the recording control, choose Aico Link and start the broadcast within
   two minutes. Stop ReplayKit in the App or Control Center. Android provides a Stop
   notification. Protected content may be blank. Screen images may include
   notifications and can be sent to the configured model during a task.
6. To switch back, attach USB and video, stop sharing and select **Wired mode**.
   This removes the App's remembered connection. The LAN access switch and
   Bluetooth bond remain unchanged. Reload open preview pages after switching.

### Optional sources

- **AirPlay** starts a temporary UxPlay receiver. Select its displayed name in
  Control Center → Screen Mirroring and enter the PIN shown in the App.
  Avahi publishes on wlan0. The rootfs builder stages UxPlay and its
  GStreamer plugins from signed Debian packages as described in the
  [build guide](../01-getting-started/build.md#airplay-runtime).
  The receiver runs without root,
  disables audio and feeds JPEG frames through an inherited pipe. It uses
  software H.264 decoding. This path has different CPU costs from H.264 passthrough.
- **Wireless ADB** requires Android wireless debugging. Use split screen if
  leaving the pairing dialog closes it. Enter the pairing port and six-digit
  code once. The app then starts capture automatically. For an already
  paired phone, select **Connect paired phone**. The board discovers the
  connection port using the phone's `_adb-tls-connect._tcp` advertisement.
  Only the requesting phone's IP is used for capture. If discovery fails,
  use the connection port from the main Wireless debugging page.
  Opening Video Preview starts a video-only [scrcpy 5.2](https://github.com/Genymobile/scrcpy/releases/tag/v5.2)
  server on the paired phone. Android encodes H.264 at up to 60 fps with a
  1280-pixel long edge and a 3 Mbps target. The board forwards video over
  WebRTC without decoding it. Audio, clipboard sync and scrcpy input are off.
  The first viewer uses H.264. A second viewer or an incompatible browser
  uses JPEG. Pausing, hiding or closing the viewer releases the encoder.
  Stop sharing in the app to end the separate Agent screenshot session too.

  Compatible phones send JPEG screenshots directly. Older versions fall back
  to PNG capture and board-side JPEG encoding. ADB capture is capped at four
  snapshot starts per second and retries up to two consecutive failed reads.
  During H.264 playback, snapshots start every 1.75 seconds, or once a
  second while the Agent or a JPEG viewer is reading them. The toolbar
  shows the video source, resolution (when space permits) and rendered fps.
  Open the chart icon for stream statistics, including cumulative decoded
  and dropped frames, packet loss and recent mean jitter buffer delay
  when available. This delay covers
  the receiver buffer only. A stationary screen can have a low frame rate.

  Select the info icon beside Video Preview for controls, keyboard
  shortcuts and zoom gestures. Press Escape or click outside either panel
  to close it.

  Android Video Preview sends manual presses, movement and release over
  a WebSocket opened when control is enabled. The board forwards them via
  Bluetooth HID and releases the device between gestures. At most two
  press or move events await acknowledgement. The browser keeps only
  the latest unsent position and sends release immediately. Touchscreens allow 85 ms for a second finger
  before starting a stationary press. Mouse presses and drags start
  immediately. A lost connection or stale frame cancels the contact.
  Automated swipes retain their existing motion profile.
  Pairing grants debugging access. Disable wireless debugging and revoke the
  pairing on the phone when no longer required.
- Stop the current receiver before choosing another. No source restarts
  automatically after a reboot. Neither AirPlay nor ADB changes the HID profile.

## Discovery and screen service

The board advertises `_aico-link._tcp.local.` on wlan0 only while HTTPS, LAN
access and a password are enabled. The instance suffix is the first eight
bytes of the SHA-256 digest of the board CA certificate in DER form, in hex.
During wireless setup, the App derives the verification code from the
TLS certificate chain. Compare it with the code on a computer connected
over USB or trusted HTTPS. Discovery and manual IP entry only locate a
candidate. The App pins the selected CA for login, remembers the CA and IP
after successful login and tries the last IP if multicast fails. It validates
the TLS chain and IP address against that CA, and checks its session before
using Wi-Fi. Agent and Config Web use ports 8443 and 443. If discovery fails,
check local network permission, multicast support, client isolation, and
session expiry. After a password or CA change repeat setup by computer or USB.

- `GET /api/link/mode` returns the mode, platform, board ID, Bluetooth bond,
  HID readiness, network state, active receiver and fresh frame status.
- `PUT /api/link/mode` with `{"mode":"wireless"}` or `{"mode":"wired"}`
  persists the preference in the Agent directory. A running device task
  blocks mode changes. USB can select the preference. Starting capture
  requires the authenticated Wi-Fi HTTPS endpoint and matching `platform`.
  Use `share: true` for a fresh upload ticket or `source` set to `airplay`,
  `adb` or `stop`. For `adb`, omit `port` for discovery or pass the connection
  port as a string for a manual retry.
- `POST /api/link/frame` accepts image/jpeg up to 1 MiB and 1280 pixels on
  the long edge, with a bearer session, `X-Capture-Ticket`,
  `X-Capture-Source` (sck, replaykit or projection) and monotonic
  `X-Capture-Uptime-Ns`. Older uploads cannot replace newer frames. Only
  the newest frame is cached in memory. After three seconds without an update,
  capture reports an error. Stopping or changing mode clears the cache.
- Use `/debug` and `/video-preview` to verify a moving image and source.
  The wireless browser controls require portrait video and a single ready
  Bluetooth peer. Exercise tap, swipe, type, release, interrupt Wi-Fi and
  verify stale frames cannot initiate a new browser action. Reconnect and
  verify a fresh screen session. Check that USB removal leaves Bluetooth
  input available and that switching back to wired never selects wireless ADB.
- In wireless Video Preview, enable control and click an editable field in the
  phone image. When the canvas has focus, type printable ASCII, use Enter,
  Tab, Backspace, Delete or navigation keys, or paste up to 128 printable
  ASCII characters. The browser sends ordered Bluetooth HID actions in short
  batches. Escape releases focus. Changing focus, hiding the page or losing
  control cancels pending input. Use the phone keyboard for other languages.
  The separate Type field accepts up to 16 printable ASCII characters.

## Bluetooth reports

The HOGP Report Reference descriptor supplies the report ID. Report 1 is
the keyboard, 2 is consumer control, 3 is the desktop absolute mouse, 4 is
the Android two-contact touchscreen and 5 is the iOS touchpad. Only one
pointer type is registered. The touchpad uses the panel's 1920 × 1080 logical
coordinate range. The service strips its in-band report ID before notifying.
Android single-touch producers are expanded into the same 13-byte layout
as two-contact input. The legacy USB device paths are ignored by the board.

### iOS touchpad in landscape

The touchpad reports in the phone panel's own coordinates, like a finger on
the glass, while the HDMI picture is always upright. In landscape a point chosen
on the screenshot therefore lands turned by a quarter, in a direction set by
which way the phone is turned:

| Phone | Sent `(x, y)` lands at |
| --- | --- |
| Portrait | `(x, y)` |
| Landscape, `turned_left` | `(1000-y, x)` |
| Landscape, `turned_right` | `(y, 1000-x)` |

Unlike the AssistiveTouch pointer, the touchpad does not clamp at the portrait
width, and re-enumerating does not change the mapping. The provider sends every
point through the inverse of the current turn, so taps, swipes, drags, and
`tap_sequence` all land where they were chosen.

The screenshot cannot tell the two landscape directions apart, so a landscape
screen starts from `turned_right`, the direction measured with an app forcing
landscape on an upright iPhone, and the direction stays unconfirmed until the
model sees where a touch reacted:

- While it is unconfirmed, `touch_gesture` sends only `tap`, `double_tap`,
  `long_press`, and `tap_sequence` that carry `"mirror_ok": true`, meaning the
  mirror `(1000-x, 1000-y)` of every touched point is also harmless. Other
  gestures would run mirrored and are refused. The screen centre is its own
  mirror.
- A `mirror_ok` touch on a landscape screen, confirmed or not, is a direction
  check. Its screenshot is taken about 300 ms after the touch, without the
  pre-action baseline, stable-screen wait, or UI grounding, because a reaction
  such as video controls can fade within seconds. It marks the aimed point
  (the last tap of a `tap_sequence`) with a red ring and its mirror with a
  blue ring.
- A check `tap_sequence` skips its layout guard and, unless `interval_ms` is
  set, waits 1000 ms between taps. That lets one call reveal controls that hide
  again (tap the centre) and press one of them: with 400 ms the second tap
  landed during the controls' appearance animation and was lost.
- The model then calls `{"type":"orientation_set","landed":"expected"}` when
  the touch reacted at the red ring, or `"landed":"mirror"` when it reacted at
  the blue ring, which flips the direction; it then redoes the touch. Because
  a check also works on a confirmed direction, this covers turning the phone
  directly from one landscape direction to the other.
- The Coordinate Debug page sends its taps as `mirror_ok`, so in landscape it
  uses the current direction (the default until confirmed) instead of being
  refused; a tap that reacts at the mirror shows which way to adjust.

The direction is dropped when the screenshot is portrait again. A screenshot
cleared by a capture invalidation keeps the direction in use.
`{"type":"orientation_probe","point":...}` remains as an optional check: it
presses a control that highlights while pressed and compares the frame at the
point and at its mirror while the contact is held.
