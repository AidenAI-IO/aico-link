# Aico MobileGym Integration

MobileGym is integrated into Aico benchmarks solely as a simulator, using the unified `benchmark/runner` framework.

## 🎯 Architecture

MobileGym **serves only as a device simulator**, exposed through the unified environment bridge API:

```text
benchmark/runner/main.py (test orchestration)
  ↓ /api/chat
Aico Go Daemon (environment-bridge mode)
  ↓ /api/providers/mnk + /api/providers/screenshot
MobileGym Bridge Server (HTTP ↔ env.step)
  ↓ env.step(action)
MobileGym Simulator (local bench_env or remote phone API)
```

**Key points**:
- ✅ Uses `benchmark/runner` for a unified test workflow
- ✅ Defines test tasks in `benchmark/suites/*.json`
- ✅ The Bridge Server exposes environment bridge interfaces aligned with the Go agent's dispatch protocol
- ✅ Connects through environment bridge mode without special configuration
- ❌ Does not use MobileGym's `SerialRunner`, `factory`, or agent registration

## 🚀 Quick start

### Option 1: Run locally (development)

```bash
# 1. Start the MobileGym simulator and Bridge Server in the background
python benchmark/mobilegym/scripts/start_simulator.py \
  --env-url http://localhost:4173 \
  --bridge-port 8888 &

# 2. Start the Aico daemon in environment bridge mode.
# When manually debugging a single task, use the same benchmark-task-id for the daemon and runner.
go run src/agent/cmd/daemon/main.go \
  --config /path/to/agent.toml \
  --environment-bridge-mode \
  --environment-bridge-endpoint http://localhost:8888 \
  --benchmark-task-id cli-task &

# 3. Run the benchmark with the standard runner
cd benchmark
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --agent-url http://localhost:8080 \
  --environment-url http://localhost:8888 \
  --benchmark-task-id cli-task
```

**Note**: The unified environment bridge mode is now used; `device.backend=mobilegym` is no longer required.

### Option 2: WebUI / CLI services (recommended)

```bash
# The WebUI builds the MobileGym simulator and agent daemon images on demand.
cd benchmark
uv run python -m runner webui
```

You can also start the environment and daemon from the CLI:

```bash
cd benchmark
uv run python -m runner start-mobilegym-env --envs 5
uv run python -m runner start-agent-daemon --environment-bridge-endpoint http://127.0.0.1:<bridge-port>
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --agent-url http://127.0.0.1:<agent-port> \
  --environment-url http://127.0.0.1:<bridge-port>
```

### Option 3: Connect the Bridge to a standalone MobileGym service

Start the virtual phone API using the MobileGym fork's `service/README.md`.
Set the same `MOBILEGYM_API_KEY` in the Bridge environment. For a service on
another host, forward its loopback port through a private tunnel or use HTTPS.

```bash
cd benchmark
uv run python -m runner start-mobilegym-env \
  --phone-api-url http://127.0.0.1:9090 --envs 2 --phone-api-timing
```

Use the printed `agent_daemon_command` and pass `environment_url` to the
runner. Use `stop_command` to stop the detached Bridge. For WebUI runs,
start `uv run python -m runner webui --phone-api-url http://127.0.0.1:9090`
instead and start MobileGym in the environment panel. The WebUI defaults to
one remote phone. For foreground debugging, run
`uv run python mobilegym/scripts/start_simulator.py --phone-api-url http://127.0.0.1:9090`.

The Bridge stays in aico-link and handles task routing. The standalone service
owns Chromium. This mode needs no local MobileGym checkout or browser
installation. Omitting `--phone-api-url` keeps local behavior unchanged.

Each slot leases a phone at startup, so keep `--parallel-envs` within free
service capacity. Active phones renew on use after five minutes. If a phone
expires after ten idle minutes, the next setup can replace it. An action
that loses its session fails without replay. Stopping the Bridge releases
the leases.

Use this mode for reset, app launch, state and route checks, screenshots and
standard phone actions. Tasks with `initial_state` require the service's
`PATCH /v1/sessions/{id}/state` extension. Native keyboard events, panel
dismissal and simulated Aico App clipboard commands use `/input` and
`/clipboard` on the same session. Split drags require contact support on
`/input`. Calendar, contacts, notifications, URL handling and app launches
through the simulated Aico App require `POST /os`. Check the service OpenAPI
document before using these extensions. The Bridge enforces simulated app
permissions and records scheduled notifications. Future notifications are
recorded only. Agent text verification still needs a vision model.

Benchmark elapsed time includes HTTP calls. Set `MOBILEGYM_ACTION_DELAY_SEC=1.0`
on the service to match the local simulator's delay before comparing runs.
Add `--phone-api-timing` to log client elapsed time and the service's
`Server-Timing` for each call. Record the backend and network conditions with results.

### Paired CI validation

On the migration branch, manually run the Benchmark workflow twice using
the same revision, model, suites and repeat count. Set `mobilegym_validation`
to `standalone` for an ephemeral Compose service on the runner and `local` for
the in-process simulator. Both use the same pinned MobileGym revision and
skip benchmark history publication. The default `disabled` uses the regular
submodule pin. Keep the submodule for the local environment and launchers.

Compare task verdicts, environment assertions, tool calls, model time and
wall time in the run artifacts. Workflow success checks artifact completeness.
Use a fixed sequence of actions to measure transport overhead separately.
Client time minus server time also includes HTTP processing and scheduling.
Same-host timings cannot predict latency to a separate server.

## 📁 Directory structure

```text
benchmark/mobilegym/
├── README.md                       # This file
├── bridge/                         # Bridge server (HTTP ↔ MobileGym env) ⭐
│   ├── remote.py                   # Standalone phone API client
│   ├── server.py                   # HTTP endpoints
│   ├── episode.py                  # Episode state management
│   ├── protocol.py                 # Protocol definitions
│   └── actions.py                  # Action conversion
├── docker/                         # MobileGym base image used by the WebUI/CLI
│   ├── Dockerfile                  # mobilegym-base target
│   └── README.md                   # Current Docker entry point documentation
├── scripts/                        # Startup scripts ⭐
│   ├── start_simulator.py          # Start the standalone simulator
│   └── configure_daemon.py         # Configure the daemon bridge
└── vendor/mobilegym/               # Upstream MobileGym (submodule)
```

**Removed components** (no longer needed):
- ❌ `adapter/register.py` - agent registration
- ❌ `adapter/aico_go_agent.py` - MobileGym Agent adapter
- ❌ `scripts/run_aico.py` - MobileGym test framework entry point
- ❌ `suites/*.yaml` - custom MobileGym suites (replaced by benchmark/suites/*.json)

## 🎯 Test definitions

All test tasks are defined in `benchmark/suites/*.json` using a unified format:

```json
{
  "name": "mobilegym_basic",
  "prompt_prefix": "You are controlling an Android emulator.",
  "global_reset": {
    "type": "agent_prompt",
    "prompt": "Please reset the device to its initial state",
    "timeout_sec": 30,
    "clear_history_after": true
  },
  "tasks": [
    {
      "id": "clock_count_alarms",
      "category": "device_operation",
      "prompt": "Open the Clock app and tell me how many alarms there are.",
      "description_for_judge": "The agent should open the Clock app and correctly report the number of alarms",
      "rubric": [
        {
          "id": "opened_clock_app",
          "check": "Post-screenshot shows the Clock app."
        },
        {
          "id": "counted_alarms",
          "check": "Final response reports the correct alarm count."
        }
      ],
      "hard_assertions": {
        "must_complete_within_sec": 120,
        "min_tool_calls": 2,
        "required_tools": ["screenshot", "touch_gesture"]
      }
    }
  ]
}
```

Use `benchmark/suites/mobilegym_scroll_regression.json` for the two fixed
Scroll Lab targets (positions 24 and 83). Final selection and irreversible
scroll overshoot are checked through `/state` and `/route`. The 100-depth
`mobilegym_scroll_sweep.json` is optional calibration, not the regression gate.

Use `benchmark/suites/mobilegym_touch_v1.json` for touch-control regressions on
built-in apps: repeated presses of the same key whose visible effect is one
character (Calculator 2 and the Phone dial pad), repeated delete presses, and
recording stopwatch laps while the time display keeps changing. Calculator
results are checked through `/state`; dial-pad digits and stopwatch laps live
in page-local UI state, so those tasks are judged from the post-screenshot. The
stopwatch task starts from the home screen because opening Clock directly at
`/` through the foreground setup leaves it on the redirect route, where tab
transitions are rejected.

## Simulated Aico App

Phone Bridge tools (`bridge_clipboard`, `bridge_calendar`, `bridge_contacts`,
`bridge_notification`, `open_url`, and the bridge path of `open_app`) normally
talk to the Aico App on a real phone. In environment-bridge mode the Agent
proxies that protocol to this bridge. Suite-runner tasks that set `aico_app`
get a simulated Aico App; tasks without it report a disconnected phone. The
Aico Launcher opts into a default active simulated App for its MobileGym
bridge, so each launched Agent route reports a connected Android App unless
the route setup explicitly overrides `aico_app`.

The simulated app has no launcher icon or UI. It runs commands through
MobileGym's own services, so results appear on screen and in `/state`:

| Command | Simulator effect |
| --- | --- |
| `clipboard_read` / `clipboard_write` | `os.clipboard` |
| `calendar_create` / `calendar_query` / `calendar_delete` | `apps.calendar.events` (new events first); `alarm_minutes_before` is ignored, as in the Aico App |
| `contacts_query` / `contacts_create` / `contacts_update` | `os.providers.contacts.contacts` (new contacts first) |
| `notification_send` | `os.notifications`; a future `schedule_at` is recorded in `aico_app.scheduled_notifications` instead |
| `open_app` | Launches an installed app by name, or the first app whose intent filter handles the URL |

Configure it per task in the suite:

```json
"environment_bridge_types": ["mobilegym"],
"aico_app": {
  "connected": true,
  "app_state": "background",
  "fgs_bridge_enabled": true,
  "permissions": {"contacts": "denied"},
  "faults": [{"command": "calendar_create", "error": "disconnect", "count": 1}]
}
```

- `connected` (default `true`): whether the phone counts as connected.
- `app_state` (`active` or `background`, default `active`): fixed for the task,
  not derived from the foreground app. In the background, `open_app` is
  rejected with `app_backgrounded`; data commands still run.
- `fgs_bridge_enabled`: reports the Android foreground service, which makes the
  Agent use the queued background route.
- `permissions`: `calendar`, `contacts`, or `notifications` set to `denied`
  return `permission_denied`.
- `faults`: each entry fails the next `count` matching commands (`command` is a
  command type or `*`) with `bridge_timeout`, `bridge_connection_closed`,
  `app_launch_failed`, or `native_module_failed`. `disconnect` also marks the
  phone disconnected for the rest of the task.

`/state` adds an `aico_app` object for assertions: `connected`,
`command_counts` and `failed_command_counts` (every command type, `0` when
unused), `commands` (type, payload, error code, method), and
`scheduled_notifications`. See `benchmark/suites/mobilegym_aico_app_v1.json`
for examples.

Tasks that query, delete, or update existing data can seed the simulator with
`initial_state`, a `window.__SIM__.setState` patch applied after the reset and
before `foreground_app_id` opens:

```json
"initial_state": {"apps": {"calendar": {"events": [
  {"id": "evt_seed", "type": "event", "title": "Standup", "allDay": false,
   "startTs": 1780363800000, "endTs": 1780365600000}
]}}}
```

Arrays replace the current value. `initial_state` also requires
`environment_bridge_types: ["mobilegym"]`.

`initial_state.files` writes text files into phone storage after the patch, so
the Agent can open them in the Files app. Each path must be under `/sdcard/`;
`mime_type` defaults to `text/plain`. The reset clears storage, so a seeded file
exists only for its task:

```json
"initial_state": {"files": [
  {"path": "/sdcard/Download/contacts.txt", "content": "Name: Ada\nPhone: +1 415 555 0100\n"}
]}
```

To check what the Agent saved regardless of order, an `environment_assertions`
value can check a list in any order. `$length` is the exact item count,
`$contains` requires at least one matching item, and each
`$exactly_once` matcher must match exactly one item. `{"$digits": "..."}`
compares only the digits, so `+1 415-555-0100` and `+14155550100` match:

```json
"os.providers.contacts.contacts": {"$length": 2, "$exactly_once": [
  {"displayName": "Ada", "phones": {"$contains": {"number": {"$digits": "14155550100"}}}},
  {"displayName": "Alice Chen"}
]}
```

Text entry: the bridge types only US-keyboard ASCII and does not advertise
native `insert_text`. While the simulated Aico App is connected, the Agent's
`enter_text` writes Chinese and other non-ASCII text through the Phone Bridge
clipboard and pastes it, as it does on a real phone. Without a connected app,
non-ASCII text cannot be entered, so tasks that test a GUI fallback after a
bridge failure should use ASCII text.

MobileGym apps do not read intent data, so the simulated app reproduces what a
phone shows: a `tel:` launch opens the dial pad and presses the number (the dial
pad has no `+` key, so a leading `+` is dropped), and an http(s) launch points
the browser's active tab at the URL. Keyboard paste (Ctrl/Cmd+V) inserts
MobileGym's clipboard, which the Aico App writes, instead of the host clipboard.

Limits: there is no Aico App screen to tap, so the Agent cannot bring the app to
the foreground or grant a permission through the GUI. Whether the browser can
render the page depends on the simulator's network access. iOS-only routes
(PiP, BLE wake, Live Activity) are not simulated.

## 🔧 Configuration

### Environment Bridge mode

Start the daemon with these command-line arguments:

```bash
go run cmd/daemon/main.go \
  --config agent.toml \
  --environment-bridge-mode \
  --environment-bridge-endpoint http://localhost:8888 \
  --benchmark-task-id cli-task
```

### Bridge environment variables

Environment variables available when starting the simulator:

- `MOBILEGYM_ENV_URL`: MobileGym web simulator URL (default: `http://localhost:4173`)
- `AICO_BRIDGE_BIND_HOST`: Bridge bind address (default: `127.0.0.1`)
- `AICO_BRIDGE_PORT`: Bridge port (automatically assigned by default)
- `AICO_BRIDGE_PUBLIC_HOST`: Bridge public address (required for Docker)

The Docker-published bridge is unauthenticated and is bound only to Docker's
host-gateway interface on Linux (`docker network inspect bridge` gateway), so
Agent containers can reach it without exposing it on every host interface.
This binding does not restrict access to Agent workers: other containers on the
same host may reach the control port, including automatically assigned ports.
Use this setup only on a trusted benchmark host. It does not provide isolation
from untrusted workloads sharing the Docker daemon.
Docker Desktop on macOS and Windows keeps the binding on loopback. Set
`AICO_MOBILEGYM_BRIDGE_BIND_HOST` to the address that `host.docker.internal`
resolves to from Agent containers when the default lookup does not match it:
a non-default Docker network, a daemon configured with `host-gateway-ip`, or
Docker Desktop on Linux (use `127.0.0.1`).

## ✅ Validation

```bash
# Check simulator health
curl http://localhost:8888/health

# Claim a task route
curl -X POST http://localhost:8888/api/setup \
  -H "Content-Type: application/json" \
  -H "benchmark-task-id: cli-task" \
  -d '{}'

# Get a screenshot for the runner/judge
curl -X POST http://localhost:8888/api/providers/screenshot \
  -H "Content-Type: application/json" \
  -H "benchmark-task-id: cli-task" \
  -d '{"format": "jpeg", "quality": 80}'

# Test an MNK provider operation
curl -X POST http://localhost:8888/api/providers/mnk \
  -H "Content-Type: application/json" \
  -H "benchmark-task-id: cli-task" \
  -d '{"operation":"click","click":{"x":500,"y":800,"button":"left","hold_ms":0}}'

# Run a single test
cd benchmark
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --agent-url http://localhost:8080 \
  --environment-url http://localhost:8888 \
  --benchmark-task-id cli-task \
  --no-judge  # Skip the judge for quick validation
```

## 📚 Related documentation

- **Unified Tool API**: [bridge/TOOLS_API.md](bridge/TOOLS_API.md) ⭐ **New**
- **Using Docker**: [docker/README.md](docker/README.md)
- **Bridge protocol**: See the Python implementation in `bridge/`

## 🐛 Troubleshooting

### Simulator fails to start
```bash
# Check MobileGym dependencies
pip install -r benchmark/mobilegym/vendor/mobilegym/bench_env/requirements.txt
playwright install chromium
```

### Bridge connection fails
```bash
# Check bridge health
curl http://localhost:8888/health
```

### Daemon cannot call device tools
```bash
# Verify daemon health
curl http://localhost:8080/health

# Verify the bridge tool catalog
curl http://localhost:8888/api/tools
```

## Input coverage and result interpretation

Environment-bridge mode keeps the Agent's `enter_text` engine: mode probing,
probe cleanup, ASCII/IME planning, and verification still run in the Agent.
Its internal ASCII keyboard primitive uses the MNK `keyboard_text` operation
instead of opening a local HID device. MobileGym sends native browser keyboard
events so undo, selection, copy/paste, and deletion retain editing semantics.
This does not validate physical USB HID or real-phone IME compatibility.

The bridge supports persistent `drag_start` / `move` / `drag_release` contact.
Start holds for 500 ms and performs the same bounded activation movement as the
Agent's local provider; release moves to the destination, holds, and lifts.
Contacts belong to one environment slot and are cancelled on episode reset,
end, or task release. Atomic `touch_actions` programs remain unsupported.

A successful screenshot preflight proves connectivity, not input coverage.
Judge traces include tool results as well as attempted calls; failed calls are
not evidence that an operation happened. Human handoff is recorded explicitly
as unfinished execution. An episode final answer can supply missing response
text, but does not itself prove task completion.

The phone-control rubric accepts a single successful long press. Device-info
navigation accepts "About phone" or "My device" and requires scrolling only
when necessary. Compare these rubric corrections separately from changes in
Agent completion rates; suite hashes identify the changed evaluation inputs.

## Device CLI parity

See the [historical CLI parity report](cli-parity.md) for the comparison of
direct UI tools and the foreground `device-cli`, including how to reproduce
the run with its archived suite.
