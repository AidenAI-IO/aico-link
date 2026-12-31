---
sidebar_position: 1
---

# Agent Overview

Aico is the AI Agent running on Aico Link hardware. Its Go implementation is
located in `src/agent/` and is built on `github.com/tmc/langchaingo`. It serves
as both a long-running daemon and the device-side tool control plane.

## Binaries

| Entry Point  | Description                                                     |
| ------------ | --------------------------------------------------------------- |
| `cmd/daemon` | Long-running daemon providing the Web UI and optional device voice loop |

After cross-compilation, the daemon binary is:

```text
output/debian-apps/apps/bin/agent
```

In the firmware, it is installed by default to:

```text
/usr/lib/aico/agent
```

## Current Capabilities

- Registered model providers: `openai`, `anthropic`, `openrouter`, `kimi`, `kimi-cn`, `volcengine`, `deepseek`, `gemini`, `ollama`
- Built-in tool calling: HID, screenshots, audio volume, shell
- HTTP Tool API for Web UI, external agents, or manual invocation
- Auto-discovery and runtime activation of skills from `SKILL.md`
- Single-agent execution loop with streamlined tool calling and response handling
- Conversation memory persistence, session memory compaction; see [Session Memory Compaction](session-memory.md)
- Device and Task Episode memory; see [Memory Plane](memory-plane.md)
- Web UI: chat history, browser recording, attachments, an inspector sidebar (connected device and screen, hardware resources, background tasks, shared files), Skill Export
- iOS Live Activity / Dynamic Island task status; see [Live Activity / Dynamic Island](live-activity.md)
- Device-side voice pipeline: VAD / STT / TTS; [Realtime Voice](realtime-voice.md)

### Web UI hardware resources

The sidebar refreshes hardware resources every second while the page is visible:
Wi-Fi interface IP addresses, RX/TX rates and cumulative byte counters, battery
percentage and voltage, CPU and NPU utilization, memory and CMA usage, and disk
usage for the root filesystem and mounted local block devices (including userdata
and mounted SD cards). Battery, CPU, NPU, memory, CMA, and disk usage use compact
meters.
Voltage appears alongside battery level; full network addresses, traffic totals,
and exact storage sizes are available under **Details**. Bind mounts of the same
block device share one disk entry. The terminal opens in a separate tab through `/webtty/`.

`GET /api/resources` returns a read-only, non-cacheable snapshot. Linux procfs
and sysfs provide CPU counters, memory and Wi-Fi statistics; Rockchip's
`/sys/kernel/debug/rknpu/load` (or `/proc/rknpu/load`) provides NPU utilization.
Memory usage excludes available memory, disk usage excludes free blocks, and
NPU utilization is the mean across reported cores. CMA usage is the contiguous
memory allocated from the reserved CMA pool (camera, NPU, and other DMA
buffers); it comes from `CmaAllocated` in `/proc/meminfo` because the RV1106
kernel keeps CMA inactive (`CONFIG_CMA_INACTIVE`), which leaves `CmaFree` at
zero. Kernels without `CmaAllocated` fall back to `CmaTotal - CmaFree`. Battery readings come from
the MCU service with a bounded timeout. Missing or unreadable metrics appear as
`Unavailable`; CPU and network rates need two samples. Requests never overlap,
hidden pages pause polling, and failed requests clear stale readings and retry.
The resource snapshot is available over the same connections as the Web UI;
the existing MCU control endpoints remain restricted to USB and loopback.

Beside hardware resources, the inspector lists **Core services** (Agent, Frame,
Audio, BLE, Config Web, MCU, Wi-Fi Proxy, Terminal). That panel polls
`GET /api/diagnostics/services` every five seconds while visible and shows each
unit's severity, CPU/memory sample, and restart count. Failure history comes
from `GET /api/diagnostics/incidents`, backed by
`/userdata/diagnostics/service-events.jsonl` written by
`aico-service-incident` when a core unit's `OnFailure=` fires. Support log
exports include that events file and the per-unit `last/` log tails.

The Agent checks the incident file every five seconds, independently of the
Web UI. On first setup or after clearing history it starts at the end of the
log. On restart it looks for the last processed record in the newest 256 KiB
and catches up from there. If that record has rotated out, it uses the
complete records in that window. Each `service.failed` event and its read
position are saved together in the EventQueue. Only the latest pending
failure per service is kept; the diagnostics file remains the full history.

The next Classic turn or new Realtime session receives the service name,
failure time, systemd result and restart count as private context, not as
live status. Failures do not trigger speech or phone notifications. Log tails
are not sent to the model.

## Run Modes

The HTTP server and Web UI start in every input mode. `input_mode` controls whether the daemon also runs the device-side voice loop:

| Mode   | Behavior                                                                    |
| ------ | --------------------------------------------------------------------------- |
| unset  | Inferred from the configured providers (`stt`, then `realtime`); with no voice providers, HTTP server and Web UI only |
| `stt`  | HTTP server and Web UI plus device recording → VAD → STT → LLM → TTS loop    |
| `realtime` | HTTP server and Web UI plus the configured realtime voice model session |

In `stt` mode, Web UI requests and device voice interactions share the same Agent runtime and run in the same daemon process.

The Web UI reveals streamed answer and reasoning text character by character,
with faster playback for large bursts. It keeps the complete received text in
memory and waits for playback to finish before reconciling completed history.
Text accompanying a tool call remains an ordinary assistant message before the
tool details, including after history reloads. It retains its pending animation
at the tool boundary; explicit stream resets discard the active draft.
History loads, background tabs, and reduced-motion preferences show text without
animation.

## Startup

Local development:

```bash
bash scripts/build-agent-webui.sh
cd src/agent
go run ./cmd/daemon -dir ./config -addr :8080
```

Device service:

```bash
/usr/lib/aico/aico-managed-env-run /usr/lib/aico/agent -dir /userdata/agent -addr 0.0.0.0:8080 -https-addr 0.0.0.0:8443 -lan-guard
```

## Built-in Tools

The conversational Agent receives every registered, currently available tool needed for memory, device operation, skill management, shell and web research, and phone data.

`current_time` and `calculator` are not registered built-in tools; the Agent uses `shell` for controller-local precise time, timezone, and deterministic calculations. `skill_manage` and `skill_mark_used` remain unavailable through the HTTP Tool API.

For tool details and HTTP invocation methods, see [Tools HTTP API](tools-http-api.md).
For the same Agent tools over MCP Streamable HTTP (`POST /mcp`), see [MCP](mcp.md).

## Python Package Environment

Firmware-provided pip, persistent Agent-installed packages under `/userdata`,
direct shell-based installation, and limited StorageMonitor cleanup are
documented in [Persistent Python Package Environment](python-packages.md). The
implementation reuses the existing `shell` tool and does not add a built-in
package-install tool.
