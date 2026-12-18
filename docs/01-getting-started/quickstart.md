---
sidebar_position: 2
---

# Newcomer Quickstart

This page is the main path for anyone touching Aico Link hardware for the first time. It follows the order **connect → flash → connect Wi-Fi → configure → run → develop → upgrade → troubleshoot**, stringing the whole onboarding flow into one page. Each step covers only the key action; details are linked to the corresponding topic docs.

> No development board yet? Start with [Try Aico on PC](try-aico-on-pc.md)
> to open Config Web and Agent Web locally, then optionally connect the Agent to
> MobileGym, an ADB target, or another compatible environment bridge.

> Voice interaction is Aico's core usage scenario. The Agent Web UI is available in every input mode. `text` mode is mainly for development and testing because it disables the device-side audio loop while keeping the HTTP interface available.

## Overview

| Step | Goal | Detailed doc |
| --- | --- | --- |
| 1 | Connect the board to the target device | [Hardware Overview](hardware.md) |
| 2 | Flash the `update.img` firmware onto the board | [Firmware Build & Flashing](firmware.md) |
| 3 | Open the config page and connect to Wi-Fi | [Config Web](../05-agent/configuration.md#config-web-the-device-config-page) |
| 4 | Configure keys such as model / tts / stt | [Agent Configuration](../05-agent/configuration.md) |
| 5 | Bring the board up and verify | [Testing & Verification](testing.md) |
| 6 | Understand the architecture and modules | [Architecture Overview](../02-architecture/overview.md) |
| 7 | Firmware build & OTA upgrade | [Firmware](firmware.md) / [OTA](../09-ota/README.md) |
| 8 | Troubleshoot when something breaks | [Troubleshooting](../08-operations/troubleshooting.md) |

## 1. Connect the Hardware

Aico Link is a single integrated board; see [Hardware Overview](hardware.md). Connect the target phone or computer to the board's Type-C port:

- the port's **Type-C video** goes through the onboard RK628F receiver into `/dev/video0` over four CSI lanes;
- the port's **USB 2.0 device** connection presents HID interfaces for pointer/touch input, Android extension keys or Consumer Control media keys, and keyboard input (attached on demand for iOS), plus the USB ECM network. On the board these are the `/dev/hidgN` nodes listed in [Hardware Overview](hardware.md#default-device-nodes);
- audio goes through the onboard codec / ALSA; networking goes through Wi-Fi or the USB gadget network.

Lightning-port iPhones and the iPhone Air are not supported by this direct
board connection; see [Hardware Overview](hardware.md#connection-to-the-target-device)
for the video and HID requirements and the separate computer-based iPhone workflow.

To control an iOS device over USB HID, turn on `Settings > Accessibility > Zoom` and turn off `Settings > Accessibility > Touch > AssistiveTouch` on the target device.

## 2. Flash the Firmware

Connect the board's Type-C port to a computer and flash the prebuilt `update.img`. The core flow is to put the board into flashing (Maskrom / Loader) mode first, then write `update.img` with the flashing tool:

On a Linux host, use the guarded flash helper so the image digest is checked
before the factory overwrite:

```bash
FLASH_TOOL=pico-sdk/tools/linux/Linux_Upgrade_Tool/upgrade_tool
IMAGE=./update.img
scripts/flash.sh inspect --tool "${FLASH_TOOL}"
sudo scripts/flash.sh flash --tool "${FLASH_TOOL}" \
  --image "${IMAGE}" --sha256 "<verified-sha256>" \
  --confirm-erase-all-data
```

See [Firmware Build & Flashing](firmware.md) for the macOS command and the
full local-build example.

The most common way to enter flashing mode is to hold the BOOT button while plugging in USB-C. **If the BOOT button does not work reliably**, log in to the board over SSH on the USB network or a TTL serial console first and ask systemd to pass the loader argument:

```bash
systemctl reboot --reboot-argument=loader
```

to enter flashing mode. Prebuilt firmware, local build paths, `upgrade_tool` usage, and the partition layout are covered in [Firmware Build & Flashing](firmware.md).

## 3. Connect to Wi-Fi

After flashing and the device boots, connect it to a computer over USB-C and open the device config page in a browser:

> On Windows this requires a system image whose kernel supports bridging (`CONFIG_BRIDGE`). Older images expose only CDC ECM, which Windows has no driver for, so a Windows computer cannot open this page over USB.

```text
http://192.168.42.1
```

`192.168.42.1` is the gateway address for both USB network interfaces, including RNDIS on Windows. When the device has no password yet, open Advanced → Device password in Config Web to set the first password over the USB cable. The config page is served by the Go Agent's `config-web` subcommand on the device (default port 80).

On the page, configure Wi-Fi first:

- Both 2.4 GHz and 5 GHz networks are supported;
- Enter the SSID and password; on save it is written to
  `/userdata/debian/wifi/wpa_supplicant-wlan0.conf`.

The config page also maintains Agent configuration and system environment variables. See [Config Web](../05-agent/configuration.md#config-web-the-device-config-page) for details.

## 4. Configure the Keys

Fill in the keys for each service on the same config page. Among them:

- **`[model_settings.model]` is required**, and it must be a multimodal LLM (the Agent needs to send screenshots to the model as image input);
- **`[voice_settings.classic.tts]`** enables voice playback (turning the model's reply into speech);
- **`[voice_settings.classic.stt]`** enables speech-to-text for voice input.

### Choosing the Agent mode

The Agent HTTP server and Web UI always start. `input_mode` selects whether the device-side voice loop also runs:

| Mode | Behavior | Use case |
| --- | --- | --- |
| `stt` | HTTP server + Web UI, with device recording → VAD → STT to text → LLM → TTS playback running in parallel | Voice interaction, with the Web UI still available |
| `text` | HTTP server + Web UI only | Mainly for testing; use the web page on port 8080 for text interaction |

`stt` mode transcribes voice to text before sending it to the LLM while serving the same HTTP interface. `text` mode is mainly for testing because it skips the device audio loop. The removed `audio` mode (raw audio sent directly to the LLM) is no longer supported.

> Note the two distinct web pages: `http://192.168.42.1` (port 80) is the device config page; `http://<device-ip>:8080` is the Agent Web UI, available in both `text` and `stt` modes.

Field meanings, minimal working config examples, and TTS/STT provider values are in [Agent Configuration](../05-agent/configuration.md).

## 5. Bring the Board Up

After the four steps above, the board is ready to run. The Agent is supervised
by `aico-agent.service` and starts with the firmware. If the board was
connected to a different computer for flashing or configuration, reconnect the
target device to the board's Type-C port before verification.

**Configuration changes**: Config Web applies supported settings online as you save them. Locale and prompt changes take effect for the next task or session boundary; only documented restart exceptions require an explicit Agent restart or device reboot, which the page indicates.

### Target Device Setup (iPhone)

To control an iPhone via USB HID with current firmware, enable these settings on the target device:

1. **Settings > Accessibility > Zoom** - On. Required for HID touch input
2. **Settings > Accessibility > Touch > AssistiveTouch** - Off. While it is on, iOS ignores the board's touch input

See [USB HID](../04-services/usb-hid.md) for details.

### Verification

Commands to verify the pipeline (Frame / Audio / Agent services, screenshots, voice) are in [Testing & Verification](testing.md). Service log locations and common service commands are in [Deployment](deployment.md).

Next comes the development part.

## 6. Architecture & Modules

Before developing, build an overall understanding first:

- [Architecture Overview](../02-architecture/overview.md): how HDMI capture, audio record/playback, USB HID, and the LLM Agent fit together, plus the main data flows.

Then dive into each module:

- [Frame Service](../04-services/frame-service.md): HDMI frame capture service
- [Audio Service](../04-services/audio-service.md): audio record/playback service
- [USB HID & Device Control](../04-services/usb-hid.md)
- [Go Agent Overview](../05-agent/overview.md): LLM runtime, tool calling, voice pipeline
- [Agent Configuration](../05-agent/configuration.md): agent.toml reference and the Config Web config page
- [Tools HTTP API](../05-agent/tools-http-api.md)

Source layout is in [Source Tree](../02-architecture/source-tree.md); boot services and runtime layout are in [Boot Services & Runtime Layout](../02-architecture/boot-services.md).

## 7. Firmware Build & OTA Upgrade

After development, build the firmware and upgrade the device:

- Native / cross-compile dev environment: [Build & Development Environment](build.md);
- Full Debian firmware build (`./debian_build.sh`) and flashing: [Firmware Build & Flashing](firmware.md);
- Over-the-air upgrade: [OTA Overview](../09-ota/README.md).

### OTA for a development build

The **Aico Link Channel Release** workflow manually publishes `dev`, `staging`, or
`prod`, selecting a business package or full OTA from the changes since that
channel's previous release. See [Channel Releases](../09-ota/channel-release.md).
For a local build that was not published, use a test device with a matching
channel, serve its artifacts from a development HTTP(S) endpoint, and point
the device at its manifest explicitly:

```bash
BASE_URL="http://192.168.1.100:8000"

ota update \
  --manifest-url "$BASE_URL/manifest.json" \
  --public-key /usr/share/keyrings/aico-ota.pem \
  --dry-run
```

The public key must match the key used by the local build. Use `--dry-run` first
to verify downloads without switching slots. See [OTA for External Developers](../09-ota/ota-external-developers.md) for hosting details.

## 8. Troubleshooting

When you hit problems, start with [Troubleshooting](../08-operations/troubleshooting.md), which covers common connection, service, video/audio, Agent, and OTA issues. Log locations are in [Deployment](deployment.md).
