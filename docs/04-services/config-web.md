---
sidebar_position: 2
---

# Config Web: Web-based Configuration Interface

Config Web is the bundled browser client served by the `config-web` subcommand
of the Go Agent binary (`/usr/lib/aico/agent`). Device operations are exposed by
the independently mountable [Device Management API](device-management-api.md),
so the page can be replaced or removed without coupling those operations to the
static UI. Configuration changes are persisted to
`/userdata/agent/agent.toml` and applied online. The page shows whether settings
are pending, applied, failed, or waiting for a device reboot.

Model discovery, STT configuration tests, storage operations, and all other
device-management calls are served directly by Config Web on port `80`. The
page does not construct cross-port Agent URLs, so Docker host-port overrides
and USB-ECM access use the same API behavior.

Advanced → Terminal is available once Config Web confirms that a device
password is set. When no password is set, the disabled row prompts the user
to set one first. In the companion app, going back from the terminal returns
to the settings WebView that opened it.

On the board, **Advanced → Reboot** asks for confirmation and reloads the page
when the device reconnects. **Reboot into recovery** instead starts the board
in [USB Loader mode](../01-getting-started/firmware.md#1-enter-maskrom--loader-mode)
for firmware flashing. Entering this mode does not erase data. Config Web is
unavailable until the board boots normally again.

## Tailscale Remote Access

On board profiles, **Advanced → Remote access** manages a separately running
`aico-tailscale.service`. Enable LAN access and set a device password first,
then select **Connect Tailscale** and open the authorization link. Install the
Tailscale client on the viewing computer or phone and join the same tailnet.
The page displays the board's IPv4 address, Agent and settings links, and the
connection type of active peers (direct, DERP relay, or peer relay). Idle peers
do not have an established path, so their connection type is not advertised.

Use the displayed `http://100.x.y.z:8080/` Agent URL or
`http://100.x.y.z/` settings URL. The tunnel encrypts traffic between devices.
The device's existing LAN-access guard and device-password login still apply.
DNS names are informational: the current DNS-rebinding protection accepts IP
addresses and localhost, not MagicDNS hostnames. This first integration exposes
HTTP URLs inside the encrypted tunnel. The existing local CA does not permit
the Tailscale `100.64.0.0/10` address range, so it cannot provide valid remote
HTTPS certificates. Browser features requiring a secure context, such as audio
capture, need a separate trusted HTTPS integration.

The integration uses TUN networking so HTTP, WebSockets, and WebRTC UDP
media can share the overlay. It does not enable Tailscale SSH, subnet
advertisements, exit nodes, accepted subnet routes, or Tailscale DNS management.
The board does not modify netfilter rules; tailnet policy and the existing
application guard control access. Tailnet policy should allow only the intended
viewers to reach the board. The [video preview](frame-service.md#browser-video-preview)
also requires policy access to the dynamically allocated UDP media ports.
A direct path is preferable for interactive video; relay latency and bandwidth
must be measured on the deployment network.

**Disconnect** stops the daemon and disables autostart while keeping its device
binding. Connecting again resumes the saved login without resetting the backend
or opening a new authorization flow. While the daemon restores its profile,
`NoState` is treated as initialization; interactive sign-in starts only after
the daemon reports `NeedsLogin`. **Sign out of Tailscale** logs out before
stopping the service; another
connection requires authorization. Both actions can terminate the page's own
remote connection. Disabling LAN access or clearing the device password also
stops remote access. Re-enable it explicitly after restoring these prerequisites.
An approved, enabled node reconnects after reboot. Nodes awaiting admin approval
show that state instead of reporting that they are online.

Debian application builds bundle the official static ARM Tailscale release,
with version and SHA-256 pinned in
[`container-install-tailscale.sh`](../../scripts/debian-apps/container-install-tailscale.sh).
Only the Unix LocalAPI socket under `/run/aico-tailscale/` is exposed to the
portal; daemon keys and the autostart marker stay in the root-only
`/userdata/system/tailscale/` directory. They survive application updates and
reboots, are excluded from normal configuration backups, and are erased by a
factory reset. Login URLs are returned only to USB owners or authenticated
administrators, are not cached, and are never passed in process arguments.

System firmware must include `CONFIG_TUN=y` and `/dev/net/tun`. Updating only
the business package cannot add missing kernel support; the page reports that
a system firmware update is required. Native PC and Launcher profiles do not
manage their host's Tailscale installation.

## Frontend Development

The frontend uses React, TypeScript, Jotai and Vite. Build static assets with
`bash scripts/build-config-web.sh` from the repository root, then serve
`src/config_web/dist` with `agent config-web --web-root`. The Docker build pins
Node and installs the npm lockfile; the device requires no frontend runtime.
Debian packaging and development launchers build the assets automatically.
See the [frontend guide](../../src/config_web/README.md) for local development,
formatting, validation and the retained editor compatibility boundary.

The shell, navigation and live views consume one shared store. Visible device
tabs observe storage every three seconds, configuration application and OTA
every two seconds, and firmware every ten seconds. Agent process status is read
on the overview, Agent log and PC voice routes that need it. USB Internet,
LAN/password and installed MCP status refresh every five seconds on their
routes. Lightweight polling continues while OTA is idle, so externally started
updates are detected. Full logs are polled only on firmware and OTA log routes.
All pollers pause while the tab is
hidden and refresh on return or browser network recovery. Saves invalidate
older reads; persisted-file revision changes refresh configuration summaries
even when the Agent is offline or has not applied an external edit. Saves also
refresh canonical validation errors. Static schema is shared across editors,
and local Agent endpoint discovery is shared for up to thirty seconds, with
rediscovery after connection failure. Polling preserves open dialogs, focused
controls and editor drafts; observation timestamps do not invalidate UI views.

## Default Parameters

| Parameter | Default Value |
| --- | --- |
| Port | `80` |
| HTTPS port | Off; the shipped unit sets `443` |
| TLS directory | None; the shipped unit sets `/userdata/agent/tls` |
| Config | `/userdata/agent/agent.toml` |
| Binary | `/usr/lib/aico/agent config-web` |
| Web root | `/usr/share/aico/config-web` |

Config Web is also served over HTTPS on port `443` with a certificate from the
board's local certificate authority, which the Agent Web UI shares on port
`8443`. Port `80` stays available for compatibility. See
[HTTPS for browser audio](../05-agent/realtime-voice.md#https-for-browser-audio)
for how certificates are issued and trusted.

## Startup

```bash
systemctl start aico-config-web.service
systemctl stop aico-config-web.service
systemctl restart aico-config-web.service
systemctl status aico-config-web.service
```

The service is enabled through the Debian systemd preset and is also pulled in
by `aico.target`.

Config Web treats the Agent configuration as a recovery resource. A readable,
parseable `agent.toml` with invalid values does not stop port 80 from starting:
the page reports the configuration as invalid, highlights the responsible
field, and keeps editing available. Startup fails only when the configuration
file itself cannot be read or decoded, such as a permissions error, a damaged
TOML document, or an invalid file target.

### PC profiles

Native host Agents use `config-web --local-agent`, which binds to loopback.
Launcher containers use `--container-agent`. Both serve the same PC settings,
including Realtime and Classic voice providers, screen and notification memory
retention, memory reset, and Agent support-log export. A memory reset clears the
running Agent's memory and conversations. On a native host the Agent keeps
running, while the Launcher also restarts the Agent service.
Board profiles expose Advanced → Factory reset (`POST /api/config/reset`,
`{"confirm":"factory-reset"}`). HTTP 202 means the request is durably accepted,
not that cleanup has finished. The board reboots and clears user configuration,
Agent data, recordings, Bluetooth bonds, Wi-Fi/proxy settings, administrator
password, access tokens, and old configuration snapshots before services start.
Device machine identity, SSH host identity, factory OTA metadata, and installed
firmware remain. Bundled skills come from the installed firmware again.
On an inserted SD card only the managed `aico/` subtree is erased; other files
are preserved. If cleanup fails, including when the SD card is unreadable, the
reset stays pending and user-data services stay stopped. After the attempt fails,
fix the cause and reboot to retry. You can retry with the original card or
with no card. Retrying without a card completes internal cleanup only. If
you insert a different card, or insert one after an attempt that started with
no card, remove it before retrying. Leave the card in place while cleanup runs.
If automatic reboot scheduling fails after acceptance, `POST /api/device/reboot`
remains available while configuration mutations stay blocked. Before deleting
data, the boot worker holds the OTA updater's configured lock and rechecks the
OTA phase. A running update, unfinished OTA recovery, or unreadable OTA state
stops cleanup and preserves the pending reset, user data, and rollback snapshots.
Finish OTA recovery before retrying the reset.

The reset also clears old OTA logs and rebuilds the swap file. If original Agent
configuration is unreadable, reset still clears the managed storage. For custom
locations, it removes identifiable recordings and speaker profiles on internal
userdata. The Advanced page reports when custom files may remain. The Agent
retries clearing the MCU wake timer until it confirms the timer is inactive.

The companion app closes the current connection and clears its setup flag,
cached conversation, board session token, and settings sync record. It reopens
first-run setup after a reset from the app or after recognizing a completed
reset on USB reconnection. Wait for the board to reboot before configuring Wi-Fi again. The phone OS may require manually
forgetting its old Bluetooth pairing; app permissions are not reset.
The legacy `reset-config` confirmation remains compatible with older clients
and performs the previous limited configuration reset, not a factory reset.
The shared voice pages retain STT/TTS credentials, models, and Extra settings.
Voice tabs select a configuration view in frontend memory without planning,
saving, or applying a mode change. The selection survives subpage navigation and
background observations; reloading restores the saved device mode. Explicit
provider selection or saving the selected provider's credentials can apply the
previewed mode through the backend's plan and save validation. Realtime requires
a saved voice credential; Classic requires both STT and TTS provider selections.
Incomplete provider selections save without enabling their mode. Board and PC
profiles share this distinction between the selected tab and saved device mode.
Device audio, board-microphone speaker enrollment, Wi-Fi, GPIO, storage
maintenance, firmware, and system-service controls remain unavailable through
the PC profile's pages and API. Full TOML editing and backup/restore remain
outside the PC settings profile; edit the instance's persistent configuration
file externally when those operations are needed.

The Launcher sets `AICO_CONFIG_WEB_PROFILE=container` for its Agent containers.
The image entrypoint selects the profile and listens on container port 80;
the Launcher publishes it on host loopback only. The overview's Agent link uses
the published Agent Web port rather than the internal container address. A
container-terminal link uses that same port and appears only when the Launcher
has enabled the web terminal. Support-log export includes Agent, model-request,
and episode logs without collecting board service logs or kernel diagnostics.
The default image disables Classic voice at startup (`AICO_CLASSIC_VOICE=0`)
because it lacks its VAD helper/models. The voice page reports this limitation:
STT/TTS configuration remains editable, but Classic is text-only until the
runtime dependencies are supplied and Classic voice is enabled at startup.
Both profiles require same-origin browser requests on a loopback hostname and
save through the existing configuration update and live-application flow.
The image's default Compose profile continues to serve the board interface.
See [Try Aico on PC](../01-getting-started/try-aico-on-pc.md).

## Access

Connect the device to your computer via USB-C. The device establishes a USB network at `192.168.42.1`. Visit:

```text
http://192.168.42.1
```

The web interface allows:
- Opening the browser terminal exposed by ttyd at `http://192.168.42.1:3000/webtty/`
- Turning LAN access on or off under Advanced → LAN access, and setting, changing or clearing the device password under Advanced → Device password; the two are independent (see [LAN Access](./device-management-api.md#lan-access))
- Switching the device language between Simplified Chinese (`zh-CN`) and English (`en-US`); this also controls user-facing Agent responses and `<tts>` content
- Switching among registered model provider types such as OpenAI, Anthropic, Google Gemini, OpenRouter, Kimi, Volcengine, DeepSeek, and Ollama
- Configuring API keys and model names
- Selecting STT/TTS providers
- Testing voice recognition and synthesis
- Applying saved settings online, retrying failures, and explicitly rebooting only when USB settings require it
- Applying saved settings online whenever the running Agent supports the change; documented restart exceptions are surfaced explicitly in the UI
- Saving a system-default or custom proxy policy with each Wi-Fi network; custom proxy credentials are never returned to the browser

The Wi-Fi dialog accepts `http://`, `https://`, and `socks5://` proxy URLs. A
saved policy is activated automatically when that SSID becomes current. The
Agent, OTA commands, managed subprocesses, and login shells continue to use
the fixed local address `127.0.0.1:18080`. That address accepts both HTTP and
SOCKS5, and the local URL scheme matches the selected upstream scheme. Switching
between HTTP and SOCKS5 restarts the Agent so its long-lived clients use the
matching protocol; switching between proxies of the same type does not. The
local SOCKS5 URL is rendered as `socks5h://` to resolve target hostnames through
the proxy; this does not change the SOCKS5 wire protocol.

`NO_PROXY` in the Wi-Fi dialog belongs only to that SSID's custom proxy. When
`Use system default` is selected, both the upstream proxy and `NO_PROXY` come
from `/userdata/system/env`; no Wi-Fi-specific `NO_PROXY` value is stored or
merged into the system setting.

While Config Web is visible, it refreshes Wi-Fi state through the lightweight
`GET /api/network/wifi/status` endpoint every second after the previous read
finishes. The settings home, navigation rail, Wi-Fi list, and network details
share those observations. Connection and forget results update the page
immediately, and a newly associated network appears before its profile is saved.
Background tabs pause polling and refresh immediately on return or browser
network recovery. Read failures clear the connection badge and mark the summary
as unknown until a fresh observation arrives. Status updates preserve keyboard
focus, open join dialogs, and unsaved proxy edits. A connected SSID has read-only
details until its profile is saved; the open detail page then enables profile
actions and adopts saved settings without overwriting proxy drafts.

The header switch saves only the top-level `locale` through
`PUT /api/config/locale`. The UI updates immediately and rolls back if
persistence fails. The last confirmed value is cached in `localStorage` for
first paint, but `GET /api/config` remains authoritative. The next Agent task
creates a new context session when the locale-specific system prompt changes; it does not rewrite the previous session. `locale` is intentionally
separate from `[voice_settings.classic.stt].language`, which only configures speech recognition.

## Configuration Application Policy

| Category changed by this implementation | Application boundary |
| --- | --- |
| Ordinary settings: locale/prompts, iteration and context limits, screenshot retention, telemetry, log retention, notifications, Live Activity, quick-capture TTL | Published online for subsequent tasks/operations; shared managers keep their identity |
| Model Settings: ordinary model/provider, credentials, endpoint, and model options | Wait for the current Agent task to finish, then replace the model client; subsequent tasks use the new settings even while a voice session remains open |
| Components: input mode, STT/TTS/realtime voice and their provider credentials, audio/VAD, HID clients, capture backend, search, quick-capture GPIO, storage policies | Drain affected work, prepare replacements, and switch components without restarting Agent; HTTP and Phone Bridge remain alive |

Existing exceptions remain: Android/non-Android USB pointer descriptor changes
and `hid.keyboard_layout` need a device reboot. Other device-type changes can
apply online. Saving system environment variables shows **Apply and restart Agent**; only
that explicit action restarts Agent. Deployment
of a new binary still requires restarting Agent and Config Web; that is separate
from changing runtime settings.

Voice component changes wait for the current voice session. Ordinary model
changes do not restart or drain the voice loop. Failed replacements
retain the previous runtime configuration and drained dialog. A held drag must
be released before HID component replacement can succeed. Old model requests
and TTS sessions retain their current provider until completion. Prompt/provider
changes open a new context session at the next task/session boundary and leave
existing transcript files intact.

The editor shows the persisted configuration even when runtime application
fails. Provider records and references remain saved; the application status
reports the error, and **Retry** reapplies the complete saved configuration.
An earlier failed voice-mode change can therefore also block a later model
save until the voice dependency is repaired or that saved change is reverted.
Saving a section preserves unsaved drafts in other fields. Manual TOML edits
and configuration imports use the same save queue and application status as
form and provider edits.

USB restart requirements survive Agent-only restarts: the bound USB descriptor
and `<config-dir>/cache/usb-boot.json` retain the active settings for the current
Linux boot ID. A real device reboot accepts the saved USB identity and layout.
Failed Quick Capture GPIO replacement retains the active configuration, so the
same saved configuration can be retried after the hardware fault is corrected.
