# MobileGym in Aico Link

The Aico Environment Bridge runs on the client host. It maps
`benchmark-task-id` to a phone lease, implements the Aico App protocol and
serves the runner and Agent through the [Environment Bridge API](../environment_bridge.md).
[MobileGym](https://github.com/AidenAI-IO/mobilegym) runs independently.
Its HTTP service manages Chromium, simulated OS operations and session limits.
Other clients can use that service directly.

## Connect to a phone service

Use the API root provided by the operator, without `/v1`. In Aico Launcher,
enter the required **MobileGym phone API URL** and the **MobileGym API key**
for the instance. Launcher keeps the key in memory until it exits. You can
also set `MOBILEGYM_PHONE_API_URL` to prefill the URL and `MOBILEGYM_API_KEY`
to supply the key when the instance has none.

For SkillOpt WebUI, benchmark WebUI or the CLI, set both environment variables.
The CLI and benchmark WebUI also accept `--phone-api-url`. The Agent uses only
the local bridge URL. Keep the service key out of command lines, reports and
Agent settings.

Aico Link never builds, starts or stops the phone service. For deployment or
local service development, follow the MobileGym
[service guide](https://github.com/AidenAI-IO/mobilegym/blob/main/service/README.md).
Use a private network or an authenticated HTTPS endpoint between hosts.
For comparable runs, set `MOBILEGYM_ACTION_DELAY_SEC=1.0` on the server.

## Start the bridge

From `benchmark/`, choose a CLI bridge or the WebUI.

```bash
uv run --locked python -m runner start-mobilegym-env --envs 2 --phone-api-timing
```

Pass the printed `environment_url` to the runner with `--environment-url`.
The Agent container uses `docker_environment_url`. Run the printed
`stop_command` to remove that launch’s lifetime file. The bridge checks
it every two seconds, then stops and releases its phones. To manage the
bridge interactively, use `uv run --locked python -m runner webui` and
select **Start MobileGym**. Use the task screen for screenshots.

On native Linux the bridge binds to the Docker gateway so containerized agents
can reach it. For a host-only client set `AICO_MOBILEGYM_BRIDGE_BIND_HOST=127.0.0.1`.
Keep this unauthenticated bridge on a trusted host.

Each slot leases one phone. Check `GET /health` for API v1 and authenticated
`GET /v1/capacity` for available slots. By default the bridge releases any partial
allocation and retries. With `--allow-partial`, it starts with the phones
already leased when the next allocation returns HTTP 429. The CLI reports
the actual count in `parallel_envs`. A running bridge renews leases even while tasks are idle.
If the bridge dies, its leases expire within ten minutes. Only a new setup
can replace a lost benchmark phone. A failed
benchmark action is never replayed. Launcher keeps idle chat sessions alive
until the instance stops. On a missing lease (HTTP 404), Launcher acquires
a fresh phone and restores the default Aico App. The bridge logs the
replacement and retries read-only GET requests once. A pending tap, text
input or other write fails with a prompt to capture the screen again.
Writes remain blocked until a successful screenshot, including after a
background renewal replaces the phone. The new phone starts at the home screen with no data from the previous phone.
Recovery can continue after a command times out. Canceled commands are
never replayed.

## CI and timing

Benchmark, Agent Experiment and Auto-Improve connect directly to the phone API
using the repository variable `MOBILEGYM_PHONE_API_URL` and secret `MOBILEGYM_API_KEY`.
Auto-Improve can reproduce daemon-only cases on earlier revisions whose
image preparer requires a MobileGym log path. MobileGym cases require a
revision with the standalone bridge. Auto-Improve rejects legacy simulator
revisions before building an image for those cases.

Jobs that run only MobileGym check capacity before building the daemon.
For mixed Benchmark jobs, the case driver checks capacity on each pass.
If the check fails, it records `mobilegym_setup_failed` for the affected cases
and runs the other cases. The batch stays incomplete. A baseline gate retry
checks the service again if any MobileGym task needs another attempt.

Benchmark CI schedules MobileGym cases with the most runnable task attempts
first. It counts only selected tasks, accounts for repeats and excludes tasks
incompatible with the target platform or bridge. Ties follow matrix order.
When several MobileGym cases can run in parallel, they share one bridge
for the batch. CI requests at most the service capacity and the combined
limits of cases that can run together. With `--allow-partial`, the bridge
opens at most two phones at a time and can start with fewer phones if
another job holds leases. CI checks all leased phones once before running
tasks. Each case still has its own `max_concurrency`, timeout and results.
Waiting for startup and preflight counts against that timeout. A case that
times out leaves initialization running for the other cases.

Each runnable attempt takes one slot before starting its Agent. After the
Agent stops and the bridge releases the task route, any active case can
reuse the slot. For example, a case capped at three can start with two and
pick up a third phone when a task in another case finishes. The case log
records the time each attempt waited for a phone as `slot_wait_ms`.
Platform skips take no slots. Task routes include the run ID so cases can
select the same task independently. The POSIX runner uses file locks in a
private temporary directory to track each slot's Agent project and route.
It confirms Agent shutdown before releasing the route. If either step fails
or a worker dies, the next claimant retries the unfinished cleanup before
reuse. Completed results survive cleanup failures. If cleanup still fails,
the claimant tries another slot. If every slot fails cleanup, the attempt
is skipped and CI marks the run incomplete.

Benchmark CI also uses phone slots for a single MobileGym case when Agent
reuse is enabled. The next attempt starts a fresh Agent process in the same
stopped container with a new token, route and config. Only a successful
shutdown and a closed log stream allow reuse. The container's writable
directories are temporary and disappear when it stops. Set the repository
variable `BENCHMARK_CI_REUSE_AGENTS` to `0` to disable this optimization.

The shared bridge returns its leases to the service after the last MobileGym
case finishes. CI reserves a private network per MobileGym slot until it
removes the retained containers. ADB tasks lease emulators from a separate
pool. Both pools use dedicated subnets when available, leaving Docker's
automatic address pools for isolated cases and external hardware. See the
[CI network budget](../../docs/10-benchmark/README.md#github-actions-ci).

Agent Experiment defaults to two phones and rejects requests above the
service capacity. A full service with no leases acquired (HTTP 429) or a
drain (HTTP 503 with `Retry-After`) triggers a retry within the startup
budget. A draining service always releases partial allocations first. CI allows 20 minutes including a final minute for
startup and cleanup. The CLI and WebUI default to a 200-second startup
budget including up to 140 seconds for retries. Each create or reset request
allows 185 seconds for queueing, browser work, cleanup and transport.
Input and full-resolution screenshot deadlines are unchanged.
A drain caps renewals at ten minutes from its start. Each replacement gets
a fresh allocation budget (`--pool-retry-sec`), including retries for failed
connections. The bridge advertises `setup_timeout_sec` in its health response
so the runner can wait through a drain at the next episode boundary. A task
in progress can still fail if the service restarts or a phone operation times out.

The bridge reads the service commit from `/health` and reports it at setup.
The runner records `mobilegym_commit` in each task's metrics. If a deployment
changes the version between tasks, `manifest.json`, the summary and the HTML
report list the distinct commits used in the run, separated by commas.

CI marks a case with multiple task versions as incomplete and reports
`mobilegym_version_mixed` in the job summary. The baseline gate discards
all verdicts from that pass and includes the affected tasks in its usual
retry. Regular Benchmark jobs rerun the affected case once within its
original time limit. Only the replacement run is eligible for publication.
If the retry also spans versions, the case remains incomplete. For each
discarded regular attempt, the workflow artifact includes `manifest.json`,
`results.jsonl` and `ci-case.log` under `runs/mixed-<run-id>-<attempt>/`.
Single-case bridges also archive `mobilegym-env.log` there. Shared bridges
keep one log for the batch under
`runs/cli-services/mobilegym-<run-id-prefix>-pool/mobilegym-env.log`.
Gate retries keep their original pass directories. If the first attempt
spans two versions and the retry passes,
the gate excludes the task from its list of flaky results.

Agent Experiment applies the same rule across all agents. If two versions
appear, it discards the comparison and reruns the entire paired schedule
once. A second mixed pass leaves the experiment incomplete with no published
comparison. Rejected attempts stay in separate `mixed-1` and `mixed-2`
directories outside the current runs.

Manual Benchmark runs with `validation_only` skip Langfuse telemetry and
publication and require no Langfuse credentials. Agent and Judge credentials
are still required. Inspect case logs and traces in the workflow artifact.

Task wall time includes HTTP calls. Initial phone allocation precedes task timing.
`--phone-api-timing` records client elapsed milliseconds and the service's
`Server-Timing` in the bridge log. The difference includes transport,
response transfer and scheduling. Compare identical actions to isolate that
cost. Model inference, tool counts and verdicts can vary between runs.

The screenshot provider requests JPEG directly from Chromium. For older
services without the `jpeg_quality` capability, non-default JPEG quality
uses lossless PNG and local conversion. Explicit PNG requests stay lossless.
Mouse and keyboard provider calls request no post-action image. The Agent
captures its own frames, while direct tools still return their usual results.

For full-screen stability polling, the bridge checks the service's
`stability_grid_v1` capability. Each supported poll takes a fresh CSS-sized
sample on the phone service and sends a 40×80 brightness grid to the Agent.
The bridge deducts time spent waiting for the phone from the polling budget.
Queueing, lease renewal and the grid request share one deadline. An expired
poll reports an unstable screen. If the service is still finishing that read,
the next screenshot can retry a busy response for up to one second after
cancellation. Older clients and services keep
the full-frame path. Conditional waits, cropped regions, tap sequence guards,
Agent observations and evaluation screenshots continue to request pixels.
In timing logs, compare `/stability-grid` separately from `/screenshot`.

## Connect GitHub Actions to the deployment host

Deploy the persistent service using the MobileGym
[service guide](https://github.com/AidenAI-IO/mobilegym/blob/main/service/README.md#operate-a-persistent-instance).
Configure these settings in the Aico Link repository under **Settings → Secrets
and variables → Actions**.

- Set the variable `MOBILEGYM_PHONE_API_URL` to the API root reachable from
  `aiden-hosted-02`, without `/v1`. Use a private address restricted to the runner
  or an HTTPS endpoint with a trusted certificate. A loopback address works only
  when the runner and service share the same host.
- Set the secret `MOBILEGYM_API_KEY` to the service's client key. Keep deployment
  credentials off the benchmark runner.

From the runner, check that `GET /health` returns `api_version: 1` and that
`GET /v1/capacity` succeeds with the client key. The service uses HTTP by
default. Keep its port closed to the public internet.

To verify a switch, dispatch Benchmark with `validation_only`, one repeat and
`suites/mobilegym_scroll_regression.json`. Confirm the reported
`mobilegym_commit` and that the leases are released. For a move, provision
and check the new host before updating the URL and key between jobs. Keep the
old host running until its last lease closes.

## Test definitions

Suites live in [benchmark/suites](../suites). The [Scroll Lab fixture](scroll_lab.json)
contains the Chinese titles and previews from MobileGym's
[`apps/ScrollLab/data/defaults.json`](https://github.com/AidenAI-IO/mobilegym/blob/d0549195beccbe08f963bf7758bef3a65fe3ac08/apps/ScrollLab/data/defaults.json)
at `d0549195beccbe08f963bf7758bef3a65fe3ac08`. When the service reports a
fixture digest, CI warns if it differs from the local copy. To check a different checkout,
run `uv run python scripts/generate_mobilegym_scroll_sweep.py --check-source "$MOBILEGYM_CHECKOUT"`
from `benchmark/`. This compares all titles and previews without writing files.
When that data changes, update the revision here, set
`MOBILEGYM_CHECKOUT` to the corresponding MobileGym checkout, regenerate the
suites from `benchmark/` and review the diff.

```bash
jq '[.items[] | {title: .title.zh, preview: .preview.zh}]' \
  "$MOBILEGYM_CHECKOUT/apps/ScrollLab/data/defaults.json" > mobilegym/scroll_lab.json
uv run python scripts/generate_mobilegym_scroll_sweep.py
```

In `mobilegym_basic.json`, the alarm task checks the full simulator list length.
The judge compares the reported total with all seven entries, including disabled
alarms and entries scrolled out of view. Review the rubric if the fixture changes.

Use `benchmark/suites/mobilegym_scroll_regression.json` for the two fixed
Scroll Lab targets (positions 24 and 83). Final selection and irreversible
scroll overshoot are checked through `/state` and `/route`. The 100-depth
`mobilegym_scroll_sweep.json` is optional calibration, not the regression gate.

Use `benchmark/suites/mobilegym_touch_v1.json` for touch-control regressions on
built-in apps: repeated presses of the same key whose visible effect is one
character (Calculator 2 and the Phone dial pad), repeated delete presses, and
recording stopwatch laps while the time display keeps changing. Calculator
results, dial-pad digits, stopwatch pause state and lap count are checked
through `/state`. The judge also reviews the action trace and screenshot. The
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
