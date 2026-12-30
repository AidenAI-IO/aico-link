# Aico Link Firmware

Website: [aico.link](https://aico.link) | Docs: [Documentation Hub](docs/README.md) ([简体中文](docs-zh/README.md)) | Community: [Join the Discord](https://discord.gg/FSmzRMk8F8)

**Aico Link** is the hardware. **Aico** is the AI Agent that runs on it.
This repository provides Aico Link firmware, hardware services, and the Aico
runtime. The board observes a target device through HDMI or wireless screen sharing and controls
it through Bluetooth HID, so Aico can operate normal mobile or desktop apps without
relying on app-specific automation APIs.

This repository contains the firmware overlay, C++ hardware services, the Go
Agent, OTA tooling, tests, and benchmark support.

![Aico Link](./aico-dev-board.png)

See the [Hardware Overview](docs/01-getting-started/hardware.md) for the board's
components and connections.

## What Aico Does

Choose [wired or wireless mode](docs/04-services/usb-hid.md) in Aico App.
The board receives video over HDMI or Wi-Fi and controls the target over
Bluetooth HID. USB provides networking for setup and wired operation. Wireless
screen sharing requires both devices on the same LAN. iPhone touch input
requires Accessibility Zoom at 1×.

## Key Features

### 1. **True Portability**
Most mobile agent projects are lab prototypes that require a laptop or desktop to run. Aico Link is:
- **Pocket-sized** — Powered entirely by your phone's USB-C port (future versions will be credit-card-sized and magnetically attach to phone backs)
- **Phone control** — Pair Bluetooth once for keyboard and touch input in both modes.
- **Production-ready** — Designed for daily use, not just research prototypes

### 2. **Fully Open**
- **Open-source firmware** — Complete C++ services and Go agent code
- **Flexible model backends** — Configure registered providers such as OpenAI, OpenRouter, Kimi, Volcengine, DeepSeek, or Ollama; use OpenRouter for Anthropic Claude and Google Gemini models
- **Exportable data** — Your memory, skills, and learned behaviors are yours to keep and migrate
- **Community-driven** — Contributions welcome; flash custom firmware freely

### 3. **Privacy-First**
- **No Aico backend** — All services (LLM, STT, TTS) are user-configured external endpoints
- **Zero data collection** — We never see your screen, conversations, or behavior
- **Self-hostable** — Run your own models; keep everything on your infrastructure
- **Auditable** — Open-source code under community scrutiny

### 4. **Adaptive Intelligence**
- **Persistent memory** — Aico remembers device-specific context, user preferences, and past interactions
- **Self-improving skills** — Skills update based on usage patterns and new workflows
- **Personalized over time** — The more you use Aico, the better it understands your habits and needs

### 5. **Real-Time Voice Interaction**
- **Hardware VAD** (Voice Activity Detection) — Wake-word-free voice control with sub-100ms latency
- **Streaming STT/TTS** — Natural conversation flow with live transcription and speech synthesis
- **Audio feedback** — Aico speaks responses and status updates

## Repository Scope

- **Firmware integration**: Debian rootfs overlay and business package, systemd services, USB gadget setup, Wi-Fi/config portal defaults, and full `update.img` generation.
- **C++ services**: `frame_service` owns HDMI capture and exposes screenshots over Unix domain sockets; `audio_service` owns recording/playback and volume state.
- **Go Agent**: the device-side LLM runtime, voice loop, skills, memory, and built-in screenshot/HID/audio/shell tools.
- **USB networking**: The board exposes `usb0` at `192.168.42.1` for the device config page and local board-to-phone communication.
- **OTA**: A/B partition updates, signed manifests, health confirmation, and `abctl` diagnostics.

The firmware has no required Aico-hosted backend. Screenshots, audio, and text are sent only to the model/STT/TTS/search endpoints you configure.

## Architecture

```text
Target display
    -> HDMI / HDMI-to-CSI bridge / CSI
    -> /dev/video0
    -> frame_service
    -> screenshot tool
    -> Go Agent
    -> HID tools
    -> ble_service (Unix domain socket)
    -> Bluetooth HID
    -> target device input

Board audio
    -> audio_service
    -> VAD / STT or audio attachment
    -> Go Agent / LLM
    -> TTS
    -> audio_service playback
```

The Agent uses Unix domain sockets for frame, audio and BLE services. Both wired and wireless modes send input through Bluetooth HID. USB provides networking. Wireless capture replaces the HDMI path with the selected screen source.

## Quick Start

To try Aico before Aico Link hardware ships, you can run it on your computer.
This PC version simulates Aico Link in software and is not an official product.
To run the Agent directly on your computer with a real Android phone or an
iPhone through USB/WDA, start with
[Local Agent with a Real Phone](docs/01-getting-started/local-agent-real-phone.md).
From the repository root, use `python3 scripts/local_agent.py android` or
`python3 scripts/local_agent.py ios` to start the selected native workflow.
It covers native startup, Config Web, phone connection, verification, and switching targets.

To try it in a Docker sandbox instead, start Config Web and Agent Web with
the [Try Aico on PC](docs/01-getting-started/try-aico-on-pc.md) guide:

```bash
docker compose up --build
```

Open `http://localhost:8000` for Config Web and `http://localhost:8080` for
Agent Web. The sandbox can also connect to MobileGym, an ADB target, or another
compatible environment bridge. For benchmark suites and reports, see
[Benchmark](docs/10-benchmark/README.md).

First-time hardware users should start with [Newcomer Quickstart](docs/01-getting-started/quickstart.md). It walks through flashing, Wi-Fi setup, Agent configuration, voice verification, and troubleshooting; its wiring steps apply only to the legacy self-assembled board.

The repository includes the BSP in `pico-sdk/`. Clone it with Git.

```bash
git clone git@github.com:AidenAI-IO/aico-link.git aico-link-firmware
cd aico-link-firmware
```

Build and audit the Debian ARM application bundle:

```bash
scripts/debian-apps/build-apps.sh all
```

Build the full firmware image:

```bash
./debian_build.sh
```

Flash a prebuilt or locally built `update.img` on Linux. The guarded helper
checks the digest and requires an explicit confirmation because a factory
flash overwrites userdata:

```bash
FLASH_TOOL=pico-sdk/tools/linux/Linux_Upgrade_Tool/upgrade_tool
IMAGE=output/debian/image/update.img
SHA256=$(awk '{print $1}' "${IMAGE}.sha256")
scripts/flash.sh inspect --tool "${FLASH_TOOL}"
sudo scripts/flash.sh flash \
  --tool "${FLASH_TOOL}" \
  --image "${IMAGE}" \
  --sha256 "${SHA256}" \
  --confirm-erase-all-data
```

The repository-root `upgrade_tool/upgrade_tool` is a macOS Mach-O binary and
is not executable on Linux. For a locally built image, the Linux tool path and
image path above are the usual defaults. On macOS, use the repository-root
tool directly:

```bash
./upgrade_tool/upgrade_tool uf ./output/debian/image/update.img
```

## Documentation

The full documentation is organized under [docs/](docs/README.md):

- [Documentation Hub](docs/README.md)
- [Product Names and Technical Identifiers](docs/02-architecture/naming.md)
- [Try Aico on PC](docs/01-getting-started/try-aico-on-pc.md)
- [Local Agent with a Real Phone](docs/01-getting-started/local-agent-real-phone.md)
- [Newcomer Quickstart](docs/01-getting-started/quickstart.md)
- [Hardware Overview](docs/01-getting-started/hardware.md)
- [Firmware Build & Flashing](docs/01-getting-started/firmware.md)
- [Build & Development Environment](docs/01-getting-started/build.md)
- [Deployment to Device](docs/01-getting-started/deployment.md)
- [Testing & Verification](docs/01-getting-started/testing.md)
- [Architecture Overview](docs/02-architecture/overview.md)
- [Frame Service](docs/04-services/frame-service.md)
- [Audio Service](docs/04-services/audio-service.md)
- [Bluetooth HID & Device Control](docs/04-services/usb-hid.md)
- [Go Agent](docs/05-agent/overview.md)
- [Agent Configuration Reference](docs/05-agent/configuration.md)
- [Tools HTTP API](docs/05-agent/tools-http-api.md)
- [UI Grounding](docs/05-agent/ui-grounding.md)
- [OTA](docs/09-ota/README.md)
- [Benchmark](docs/10-benchmark/README.md)
- [SkillOpt](docs/11-skillopt/README.md)
- [Troubleshooting](docs/08-operations/troubleshooting.md)

## Contributing

Contributions are welcome for firmware, services, Agent runtime, skills, tests, benchmarks, and documentation. Before contributing, read [LICENSE](LICENSE); it defines the dual-license terms, contribution license grant, patent terms, and hardware-design licensing notes for this repository.

Do not commit secrets, device-specific credentials, or local environment files.

## License

This repository is distributed under the dual-license terms described in [LICENSE](LICENSE), with the AGPL-3.0 text included in [LICENSE-AGPL-3.0](LICENSE-AGPL-3.0). Third-party components keep their own licenses; see [NOTICE](NOTICE) for details.
