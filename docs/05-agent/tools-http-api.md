---
sidebar_position: 3
---

# Tools HTTP API

In every input mode, the Agent exposes Agent-owned tools that can be safely invoked via HTTP for external agents or manual calls. Tools reserved for the Agent's own use (such as `skill_manage`, `config_update`, and `read_image`) are not exposed via HTTP.

For MCP Streamable HTTP on the same Agent (`POST /mcp`), see [mcp.md](./mcp.md).

## Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/tools` | List HTTP-visible tools with descriptions, input modes, examples, and HTTP bindings |
| `POST` | `/api/tools/{tool_name}` | Invoke the specified tool |
| `POST` | `/api/device-cli/wait` | Standalone conditional wait, e.g. `["wait","--change","1500"]`. Poll from the first fresh sample and return `changed`, `stable`, `timed_out`, `elapsed_ms`, `samples` and an optional `reason`. Plain waits run locally. |
| `POST` | `/api/device-cli/drag` | Run a composite or split drag start on the controller. The standalone CLI sends a JSON array such as `["drag","100","250","800","900"]` or `["drag-start","100","250"]`. |
| `POST` | `/api/device-cli/type` | Run `type --at` from a JSON argument array such as `["type","--at","500","650","Hello"]`: tap the field, wait for it to settle (at most 1 second), then enter the text through the same route as `enter_text` without `route`. |
| `POST` | `/api/device-cli/app` | Run an app command from a JSON argument array, such as `["app","clipboard","read"]`. App typing requires `app_connected`, `app_fgs_enabled`, or `app_pip_enabled`. Supported app-data operations can also use BLE Wake on backgrounded iOS or a usable return-entry route. |
| `GET` | `/api/tool-skills` | Generate a `SKILL.md` bundle suitable for external agents |

## Request Format

JSON object input:

```json
{
  "input": {"command": "pwd"}
}
```

Raw string input:

```json
{
  "raw_input": "{\"command\":\"pwd\"}"
}
```

Use `raw_input` when you need to pass a raw string. Most tools (including skill tools) describe their input with JSON examples in the catalog:

```json
{
  "raw_input": "planner"
}
```

## Response Format

```json
{
  "tool": {
    "name": "shell",
    "category": "system",
    "description": "...",
    "input_mode": "json",
    "example_input": "{\"command\":\"pwd\"}",
    "args_schema": {
      "type": "object",
      "properties": {
        "command": {"type": "string"}
      },
      "additionalProperties": false
    },
    "http": {
      "method": "POST",
      "path": "/api/tools/shell"
    },
    "agent_exposed": true,
    "ui_operation": false
  },
  "raw_input": "{\"command\":\"pwd\"}",
  "output": "...",
  "is_error": false,
  "duration_ms": 12,
  "called_at": "2026-05-18T12:34:56Z"
}
```

Tool execution failures are also returned in JSON format. Check:

- `is_error`
- Whether `output` contains error information
- Whether the HTTP transport succeeded

## Catalog Scope

The HTTP catalog is generated from registered Agent-owned tools at runtime. It can include diagnostic and external-agent tools that are intentionally absent from the default conversational Agent prompt.

`current_time` and `calculator` are not registered and therefore do not appear in either the conversational or HTTP tool catalogs. Use `shell` for controller-local precise time, timezone, and deterministic calculations.

## Platform-Specific Conversational Catalog

The conversational Agent tool catalog is filtered by the global `[basic_settings.device].device_type` state. Valid configured device type values are `iOS`, `Android`, `macOS`, `windows`, and `linux`; the runtime derives lowercase platform identifiers (`ios`, `android`, `macos`, `windows`, `linux`) from those values for tool-catalog filtering. Tools with no platform metadata are treated as portable.

Platform-specific tools should stay registered and HTTP-visible for manual diagnostics unless they are unsafe or impossible to invoke directly. The platform split applies to the model-facing catalog so the model is not taught tools that cannot run for the current device.

When adding or changing a tool, use this rule:

- Prefer one semantic tool that reads runtime `device_type` internally when the capability is the same across platforms.
- Add platform metadata in `builtInToolSpecMetadata` when the tool cannot run on every configured device type, its schema or description would imply the wrong platform behavior, or the supported action set is materially different.
- In `builtInToolSpecMetadata`, use derived platform identifiers: `ios` and `android` for phone-companion capabilities, `macos` for Mac desktop bindings, and add `windows` or `linux` only after the tool has verified bindings for those platforms. Do not use these lowercase identifiers as documented `[basic_settings.device].device_type` values.
- Do not ask the model to pass platform/device/os arguments for platform selection; the runtime derives the platform from global `device_type` state.
- If a tool has platform-specific subcommands, make its runtime `ArgsSchema()` list only the subcommands active for the current `device_type` (for example `quick_action.action` and `touch_gesture.type`).
- When a nominally platform-specific namespace has a portable subset, expose only that subset on other platforms instead of hiding the namespace entirely; for example non-Android `keyboard_tap` may list only the media-key `KEYCODE_*` volume, media, screenshot, and brightness aliases.
- Add focused tests for `AgentToolsForPlatform`, `Runtime.availableTools()`, or platform-specific tool schemas whenever a tool is introduced or moved between platform groups.

Once an HID-affecting tool invocation is accepted, its execution is independent
of the client socket and has a five-minute server-side timeout. This is important
when the client reaches the board through USB ECM: attaching or detaching the
iOS keyboard briefly re-enumerates the USB composite and may drop the HTTP
connection, but the tool continues running and still detaches the keyboard at
the end. The caller may need to reconnect and observe the resulting screen if
the response socket was lost. This applies to keyboard, pointer/touch,
composite text/search, and quick-action tools that can participate in the
serialized HID flow. Composite tools attach the keyboard on first HID input and
reuse it within the invocation. Standalone keyboard requests detach at the end;
standalone low-level touch and media-key requests do not attach a keyboard. Other HTTP
tools retain normal client-cancellation behavior.

The HTTP catalog is a separate policy. It exposes registered operational and specialized tools together with their `args_schema`, but the following tools are never listed or callable through the default HTTP Tool API:

- skill maintenance: `skill_manage`, `skill_mark_used`;
- the Agent's own settings edits: `config_get`, `config_update` (Config Web is the HTTP surface for settings);
- `read_image`;
- context navigation: `fold_subtask`, `utg_search`, `utg_goto`;
- internal launch helpers: `search_launch_app`, `bridge_open_app`;
- tools proxied from external MCP servers.

Each descriptor also reports how the conversational model sees the tool:
`agent_exposed` tells whether the model can call it, `agent_platforms` lists the
device platforms where it is shown (omitted when it is shown on all platforms),
and `ui_operation` marks tools that observe or operate the visible device UI,
such as `screenshot`, `touch_gesture`, and `quick_action`. Clients that need the
model's UI surface for a platform, such as benchmark harness comparisons,
select tools with all three fields instead of maintaining their own list.

For app launch requests, inspect the latest screenshot first. If the requested app icon or card is clearly visible, unique, and unobscured, use `touch_gesture` on its visible non-overlapping center instead of `open_app`; use `open_app` only when the target is not clearly tappable or a direct tap did not produce a verified result. Both `open_app` and `open_url` return a post-action screenshot; always inspect it before answering or continuing. `ok:true` only means that the OS accepted the launch request, not that the requested app or page is visible.

The Android visible-UI fallback starts with the remembered launcher search entry,
or the app drawer on first use. Its entry screenshot check also looks for the
requested app icon. A clearly identified launcher icon is tapped directly and
the resulting app screen is verified before success is returned. If no target
icon is visible, the existing search-field and alternative-entry flow continues.
This avoids searching for an app that is already visible in the drawer.

Conversational `touch_gesture` calls with missing standard-gesture fields are
rejected before baseline capture. A swipe must include `type:"swipe"`, `start`,
and either `end` or `direction` together. Every supplied `point`, `start`, or
`end` must be an object containing both numeric `x` and `y`; zero is valid,
while missing or null coordinates are rejected before capture. The error
includes complete tap and swipe examples so a retry can retain all required
fields.

## curl Examples

```bash
curl http://127.0.0.1:8080/api/tools

curl -X POST http://127.0.0.1:8080/api/tools/aico_status \
  -H 'Content-Type: application/json' \
  -d '{"input":{}}'

curl -X POST http://127.0.0.1:8080/api/tools/shell \
  -H 'Content-Type: application/json' \
  -d '{"input":{"command":"pwd"}}'

curl -X POST http://127.0.0.1:8080/api/tools/keyboard_text \
  -H 'Content-Type: application/json' \
  -d '{"input":{"text":"hello from API"}}'

curl -X POST http://127.0.0.1:8080/api/tools/screenshot \
  -H 'Content-Type: application/json' \
  -d '{"input":{}}'

curl -X POST http://127.0.0.1:8080/api/tools/weather \
  -H 'Content-Type: application/json' \
  -d '{"input":{"location":"Shanghai"}}'
```

`aico_status` takes no arguments. It reports the Aico Link controller's hardware resources, not those of the connected phone or computer. It uses the same readings as the Web UI's **Hardware resources** panel: battery level, voltage and charge state, Wi-Fi addresses and RX/TX rates in bytes per second, CPU and NPU utilization, memory, CMA and disk usage. Each call samples CPU and Wi-Fi counters twice, about 250 ms apart. Unavailable readings are `null`; other readings remain available.

A successful `screenshot` output typically includes `width`, `height`, `format`, `size`, and base64 JPEG `data`.
`screenshot` accepts an optional `{"grounding":true}`; without it the screenshot is plain whatever the UI Grounding setting. When `ui_grounding_enabled` is on (the default), the post-action screenshots of `touch_gesture`, `keyboard_tap`, `quick_action`, `mouse_move`, `mouse_scroll`, `enter_text`, `open_app` and `open_url` are grounded the same way. The Agent then runs the UI-DETR component detector on the screenshot (see [UI grounding](ui-grounding.md)), draws numbered Set-of-Mark boxes on the returned image, and adds a `grounding` object, `{"elements":[{"id":1,"center":[x,y],"box":[x1,y1,x2,y2]},...]}` in normalized 0-1000 coordinates, the units `touch_gesture` takes, at most 50 elements, highest detector score first. `action_output` stays `ok`. Low-score, duplicate and screen-sized boxes are left out, so some controls may not be marked. If detection fails, the plain screenshot is returned and `grounding.error` gives the reason; on a device without the detector it says grounding is unavailable.
If the display rotates before a coordinate action can be sent, the tool returns
`is_error: true` with `tool_error.details.action_dispatched: false`. The `output`
still carries the fresh screenshot so callers can choose new coordinates.

A successful `wait_for_stable_screen` output includes stability fields `ok`, `stable`, `elapsed_ms`, optional `frames_differed`, `ignored_motion_blocks` and `last_diff`, and also returns a screenshot with `width`, `height`, `format`, `size`, and base64 JPEG `data`. The wait compares consecutive frames on the same 40 by 80 block grid as the post-action structural detector (top 8% ignored, inside the phone screen's active area); a block changes when its mean luminance moves more than `screen_stable_diff_threshold` (default 6), and the screen is stable once no more than 1% of blocks change for `screen_stable_ms`. Blocks that change in three consecutive comparisons are treated as continuous motion (video, carousel, clock) and left out, reported as `ignored_motion_blocks`, unless they cover more than 20% of the grid, which is a transition that is waited out. `frames_differed=false` means no frame change was observed during the wait window; it is not the post-action `screen_changed` before/after signal.

On a local board, the tool holds a capture session through the final screenshot. With no explicit `timeout_ms`, it allows up to 10 seconds for a fresh HDMI frame before starting the configured stability window. An explicit `timeout_ms` skips this extra wait.

`stable=false` means the wait expired without confirming stability. If no fresh frames could be compared, for example during HDMI negotiation, the result includes `reason: "capture_unavailable"` and omits `frames_differed`. This does not indicate motion. The final screenshot is still a best-effort observation.

`enter_text` accepts an optional `route` field: `device` skips the companion
app, and `app` uses only the app clipboard route when at least one of
`app_connected`, `app_fgs_enabled`, or `app_pip_enabled` is true. Omit
`route` to retain the existing automatic selection and safe fallback.

Before executing `keyboard_tap`, `mouse_move`, `mouse_scroll`, or `touch_gesture`, the system captures a best-effort baseline. After successful execution it waits for screen stability (or until timeout) and automatically takes a final screenshot. Their `output` is JSON containing the original action result `action_output`, `screen_stable`, `stable_wait_ms`, optional `screen_changed`, and the final screenshot's `width`, `height`, `format`, `size`, and base64 JPEG `data`. `enter_text` also captures a best-effort baseline and returns a short-delay post-action screenshot, but does not perform the stable-screen wait; its `screen_stable` and `stable_wait_ms` fields are omitted. When present, post-action `screen_changed` compares the baseline with the final screenshot using the PR #442 structural detector: it ignores the top 8% of the image, averages a 40 by 80 block grid, and requires more than 1% of blocks to exceed the color-difference threshold. In absolute-mouse mode (iOS), blocks around the pointer's previous position and the position the action left it at (a square 5% of the screenshot width on each side) are not counted, because moving the pointer alone changes a dozen or more blocks even when a tap hit nothing. That square also covers feedback drawn at the touch point, such as a selection ring, a placed piece, or a confirm mark, so a `tap`, `double_tap`, or `long_press` is also checked there: `screen_changed` is true when the mean absolute luminance in the ring between 3% and 5% of the screenshot width around the tap point differs by more than 4 (0-255). The iOS pointer disc stays inside that inner 3%, and moving or hovering it changed the ring by under 1 on the board. If the best-effort baseline was unavailable, `screen_changed` is omitted; treat `screen_changed=false` as no meaningful change only when the field is present. `last_diff`, when present, remains a stability-wait diagnostic.
For `touch_gesture`, use the standard `type` syntax for normal taps, long presses, swipes, scrolling, and draggable targets. `type:"tap_sequence"` taps `points` (2 to 32 named `{x,y}` objects) in order in one call, waiting `interval_ms` between taps (default 250, range 80 to 2000). Use it only when every target is visible in the latest screenshot and the taps do not change the layout, such as keypad digits, calculator keys, PIN pads, or several checkboxes. The runtime always checks the screen between taps; the check cannot be turned off. It parks an absolute-mode pointer on the first target, captures a raw baseline frame, and after each tap compares a patch around every target that has not been tapped yet (about 7% of the phone-screen width, allowing a 2-pixel shift) with the baseline. When any remaining target, including one the sequence taps again, differs by more than 30 in mean absolute luminance, the remaining taps are not sent; the pointer and press highlight on a just-tapped key stay well below that. As a backstop, the sequence also stops when more than half of the phone screen's progress-grid blocks differ from the baseline. Patches are located inside the phone screen's active area, so black bars around a mirrored phone do not matter. If the baseline frame cannot be captured, no tap is sent. `action_output` is JSON with `requested`, `executed`, `stopped_early`, and `stop_reason`, and the post-action screenshot marks every executed tap. The sequence is one tool call, so it receives one post-action screenshot and one loop-guard progress check. Atomic `actions` (`touch_down`, `move_to`, `wait`, `touch_up`) are a low-frequency advanced option only for uninterrupted custom contact timing that no standard gesture type can express; actions run as one contact-preserving input program, and every sequence that starts `touch_down` must finish with `touch_up`. Atomic `move_to` accepts optional `speed` in normalized coordinate units per second; its duration is calculated from the preceding point, while an explicit `duration_ms` takes precedence. Omitting both preserves immediate movement. Moving a draggable target must never use atomic actions. Call `drag_start` at the current target point; it performs its screen-stability wait internally while preserving contact and returns the final screenshot with `screen_stable`. When `screen_stable=true`, confirm the destination from that screenshot and call `drag_release` at the confirmed point. When `screen_stable=false`, runtime automatically moves back to the original `drag_start` point and releases the contact; inspect the returned screenshot and retry the complete drag flow instead of calling `drag_release`. Do not call `wait_for_stable_screen` separately in the normal drag flow or determine a destination from a `screen_stable=false` result. The start call holds for 500ms, then moves 200 normalized units at 500 normalized units per second (a 400ms interpolated move) without releasing when the screen becomes stable; the release call moves directly, holds for 200ms, then releases. The former one-call `type:"drag"` is unsupported. Parameterized swipes use `type:"swipe"`: provide `start` plus either `end` or `direction`; `speed` defaults to 2500 normalized coordinate units per second. `duration_ms` is optional: it overrides timing for `start` + `end`, or controls travel for `start` + `direction` (`speed * duration_ms / 1000`). Without it, a directional swipe travels to the corresponding edge. `hold_before_ms` and `hold_after_ms` are optional dwell times in milliseconds before movement and before release (default 0). `steps` optionally sets the HID interpolation count (default 24; larger values make motion smoother). Back/home fallbacks are explicit edge-aligned swipes, e.g. `start.x=1` or `start.y=999`.
`weather` supports location names or latitude/longitude coordinates, fetching geocoding, current weather, and short-term forecasts from Open-Meteo at runtime.
`wait_for_wakeup` is a terminating runtime tool. After a successful tool call, it immediately ends the current Agent run and returns the voice interaction to waiting for the next wakeup; it does not ask the model to provide an additional final answer. The run result will set `wait_for_wakeup_requested` / `wait_for_wakeup_reason`; the old fields `sleep_requested` / `sleep_reason` are retained as compatibility aliases only. Treat goodbye, "nothing else", stop listening, go idle, standby, sleep, or wait for the next wakeup as conversation-control requests for this tool—not as device or backend service-operation requests. Say a short farewell in the same response and call `wait_for_wakeup` in that turn; a spoken farewell alone does not end the Classic session.
## Recommendations for External Agents

- Prioritize capability discovery via `GET /api/tools`
- When screen operations are needed, `screenshot` first, then click/input
- After successful click/input actions, directly check the post-action screenshot returned by that tool; no need to immediately call `screenshot` again
- For mouse and touch, use normalized 0-1000 coordinates
- When accessing via private IP or USB network adapter, note proxy bypass: set `NO_PROXY` / `no_proxy`
- For long-running `shell` tasks, use background sessions as described in the tool documentation, and stop them when done
- When the user says goodbye or asks to sleep / stop listening / go idle / wait for the next wakeup, call `wait_for_wakeup` in the same turn as a short farewell; do not pretend standby with a normal text reply alone

The default backend agent operates the device through
[`device-cli`](device-cli.md). The tool HTTP endpoints remain available to the
CLI and external callers; catalog metadata describes the underlying tool
registry, which the conversational runtime can further restrict.
