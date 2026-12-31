# Benchmark User Manual

This document describes the design and usage of the Aico benchmark under the
current `benchmark/` directory. Aico is the AI Agent running on Aico Link
hardware; benchmarks can also use hardware-free environment bridges. The
official website is [aico.link](https://aico.link). Recommended entry points:

- WebUI: best for day-to-day runs, multiple suites, MobileGym concurrency, and
  viewing reports interactively.
- CLI: best for scripted runs, single-suite debugging, rejudge, compare, and unit
  tool tests.

For Aiden, pi, OpenClaw, Claude Code, and Codex comparisons, use **Agent experiments** in the WebUI or the
`experiment` CLI command. See [Native agent experiments](experiments.md) for
setup, supported tasks, comparison semantics, and the CI policy.

The commands below assume you have entered `benchmark/` from the repo root:

```bash
cd benchmark
uv sync
```

## 1. Design overview

### 1.1 Core goal

The benchmark evaluates the Aico Agent on phone UI, memory, planning, perception,
and similar tasks. It separates "running the task" from "scoring":

1. The Python runner reads `benchmark/suites/*.json`.
2. The runner calls the Aico Go Agent daemon over HTTP.
3. The agent calls tools to operate a device or simulator based on the prompt.
4. The runner collects artifacts: history, trace, pre/post screenshots, logs.
5. Hard assertions run first as deterministic checks.
6. An optional judge model then scores offline against the rubric, trace, and
   screenshots.

The benefit of this design: task execution depends on a real agent and
environment, but scoring can be re-run offline; on failure you can inspect the
full trace and screenshots without re-operating the device.

### 1.2 Main components

| Component | Location | Role |
| --- | --- | --- |
| Suite | `benchmark/suites/*.json` | Defines tasks, prompts, rubric, hard assertions, setup |
| Runner | `benchmark/runner/main.py` | CLI entry point; runs suites and generates reports |
| WebUI | `benchmark/runner/webui.py` | Web console; manages suites, jobs, environments, logs, reports |
| Agent client | `benchmark/runner/agent_client.py` | Calls the Go agent's `/api/chat`, `/api/tools/*`, `/api/history` |
| Judge | `benchmark/runner/judge.py` | Calls an OpenAI-compatible endpoint; scores using pre/post screenshots and the trace |
| MobileGym bridge | `benchmark/mobilegym/bridge/` | Wraps a MobileGym env as an environment bridge API |
| ADB Android bridge | `benchmark/adbandroid/` | Wraps an Android emulator/physical device as an environment bridge API via adb (see its README) |
| Desktop bridge | `benchmark/desktop/` | Wraps the host macOS/Linux/Windows desktop through pyautogui as an environment bridge API |
| Docker daemon worker | `benchmark/docker/Dockerfile.agent-daemon` | The isolated agent daemon the WebUI starts when running a job |

### 1.3 Execution flow

The main flow for a single task lives in `runner/runtask.py`:

1. Check that the agent daemon is reachable.
2. Clear the agent conversation history.
3. If `environment_url` is set, call the environment's `/api/setup`.
4. Run the suite/task's optional setup.
5. If `environment_url` is set, fetch `pre.jpg` via `/api/providers/screenshot`.
6. Call the agent's `/api/chat` with the actual prompt.
7. If `environment_url` is set, fetch `post.jpg` via `/api/providers/screenshot` again.
8. Extract the tool trace from the agent history.
9. Run the hard assertions.
10. If the judge is enabled, submit the rubric, trace, final response, and
    pre/post screenshots and the full task prompt (including answer options) to
    the judge model.
11. Write `manifest.json`, `results.jsonl`, `summary.md`, `report.html`, and each
    task's artifacts.
12. If `environment_url` is set, call `/api/release` to free the task route.

The judge currently uses only two images: `pre.jpg` before the task and `post.jpg`
after. It does not consume every intermediate screenshot.

### 1.4 What is an environment bridge

The environment bridge is the unified HTTP protocol the benchmark uses to connect
to a real device, a simulator, or another environment. Both the Go agent and the
MobileGym bridge implement this interface set; environment bridge mode wires the
agent's screen and MNK providers to the selected bridge.

Typical scenario:

- The WebUI starts an isolated Docker agent daemon per job/task worker.
- That daemon uses `--environment-bridge-mode` to wire its screen and MNK
  providers to the selected environment bridge.
- From the agent's perspective it still calls ordinary tools such as
  `screenshot`, `touch_gesture`, and `keyboard_tap`; those tools use the injected
  providers.
- The bridge receives `POST /api/providers/screenshot` and
  `POST /api/providers/mnk` requests.

Notes:

- The environment bridge is the single channel through which the agent performs
  actions and the runner initializes the environment and captures pre/post
  screenshots.
- The runner does not obtain pre/post screenshots through agent tool calls; it
  calls the environment bridge's `/api/providers/screenshot` directly.
- `run --agent-url ...` on the CLI calls the specified agent directly and does not
  start an environment bridge automatically; if you need an environment bridge you
  must start the daemon yourself and pass the relevant daemon parameters.

#### Mock Aico companion app environments

Phone Bridge strategy tests usually do not need a physical phone or emulator. A
suite can declare a default `mock_environment`, and each task can override it, to
start an in-process scripted environment bridge that provides:

- A fixed Phone Bridge runtime state, including iOS/Android, foreground/background,
  iOS PiP Bridge, and Android FGS Bridge.
- Deterministic responses for contacts, clipboard, calendar, notifications, app
  search, and text-entry tools.
- A generated phone screen artifact whose text can change after scripted tool
  calls; prompt-conditioned policy suites do not require the Agent to inspect it.

Keep these suites in a separate directory such as `suites/aico_app/`. Prefer one
policy-matrix suite with task-level mocks when cases only differ by runtime state
or scripted tool results. A suite-level mock remains useful as a default; an
individual task may override it. If there is no suite-level default, every task
must declare its own mock.

The Notes entry suite declares three UI states directly in task prompts, so the
benchmark tests policy selection without mixing in visual perception:

| Prompt-defined UI state | Expected app-entry policy | Suite |
| --- | --- | --- |
| Blank Notes editor already visible | Do not reopen or search; enter text directly | `notes_entry_policy_v1.json` |
| Home screen with Notes icon visible | Click the visible icon; do not search | `notes_entry_policy_v1.json` |
| Notes page/icon not visible | Use `search_launch_app`; do not use `bridge_open_app` | `notes_entry_policy_v1.json` |

All three return the same fixed Biden contact, hide the unavailable
`bridge_open_app`, require `enter_text`, and forbid a separate
`bridge_clipboard` staging call.

`phone_bridge_data_policy_v1.json` covers contacts, calendar query/create,
clipboard read/write, and notifications across these runtime policies:

| Runtime state | Expected Phone Bridge policy |
| --- | --- |
| iOS background, PiP disabled, Dynamic Island return entry reachable | Call the `bridge_*` data tool directly; the tool restores the companion app internally before sending the command. Do not click Dynamic Island manually. |
| iOS background with PiP enabled | Send background-safe data commands directly through the PiP queue. |
| Android background with FGS enabled | Send background-safe data commands directly through the FGS queue. |

`bridge_open_app` is excluded in all of these background-policy cases. PiP and
FGS keep data commands available; they do not turn app launch into a
background-safe operation.

Run it with:

```bash
uv run python -m runner run \
  --suite suites/aico_app/phone_bridge_data_policy_v1.json \
  --auto-agent-setup \
  --no-judge \
  --verbose
```

Do not pass `--environment-url`: the suite starts and owns its mock environment.
On the WebUI, selecting only mock suites automatically shows
`Mock Aico companion app environment`; clicking Run skips the device picker and uses the same isolated
task-worker path. Do not mix mock suites and real-device/MobileGym suites in one
job.

On the CLI, mock suites require `--auto-agent-setup` so every task gets an isolated
daemon and benchmark token. The runner uses that token to call the benchmark-only
`/api/benchmark/phone_bridge_state` endpoint before the task. The endpoint is not
registered on a normal daemon without a benchmark token.

#### Real Aico companion app connection capabilities

`suites/aico_app/connection_capabilities_v1.json` validates the real end-to-end
route introduced by Phone Bridge proxy mode:

```text
Aico companion app -> environment bridge -> per-task Agent daemon -> Agent tool -> Aico companion app
```

Unlike the mock policy suites above, this suite requires a physical iOS or Android
phone. It covers:

- forwarding the App's environment snapshot into task runtime context;
- semantic app and HTTPS URL opening;
- a clipboard write/read/restore round trip;
- a calendar create/query/delete round trip with stale-fixture cleanup;
- a contact query/update/restore round trip; and
- local notification delivery with a structured result.

Before running it:

1. Connect the Aico companion app to the environment bridge and grant Contacts, Calendar,
   and Notification permissions.
2. Create exactly one contact named `Aico Benchmark Fixture` with phone
   `+1 202-555-0199`, email `benchmark-contact@example.com`, organization
   `Aico Baseline`, and note `managed benchmark fixture`.
3. Keep the phone unlocked. Each task's setup returns to the Aico companion app so a
   foreground connection is available before the scored prompt.

Fixture names and frozen task examples keep their original literal text for
repeatable results; do not rename the provisioned contact or its baseline
organization.

The contact case restores every field after verification. It intentionally does
not benchmark contact creation because the App capability has no contact-delete
operation, so a repeated suite could not clean up safely. The clipboard and
calendar cases also restore their initial state; a notification is the only
intentional transient side effect.

Run one platform at a time:

```bash
uv run python -m runner run \
  --suite suites/aico_app/connection_capabilities_v1.json \
  --auto-agent-setup \
  --environment-url http://<environment-bridge-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --verbose
```

Use `--target-platform android` for Android. Do not use this suite with the mock
environment: its purpose is to verify that the bridge forwards the real Aico companion app
connection, status, commands, and structured responses.

Example schema:

```json
{
  "tasks": [
    {
      "id": "ios_dynamic_island_contacts_query",
      "prompt": "iOS，Aico 在后台，PiP 未开启，灵动岛入口可达。查询 Biden。",
      "mock_environment": {
        "phone_bridge": {
          "connected": false,
          "platform": "ios",
          "app_state": "background",
          "return_entry": "dynamic_island",
          "return_entry_available": true,
          "pip_bridge_enabled": false,
          "fgs_bridge_enabled": false
        },
        "screen_text": "Aico Dynamic Island return entry is reachable.",
        "tools": {
          "bridge_contacts": {
            "input_contains": {"action": "query", "query": "Biden"},
            "output": {
              "ok": true,
              "restored_from_return_entry": true,
              "contacts": [{"name": "Biden", "phone_numbers": ["+1 202-555-0147"]}]
            }
          }
        }
      }
    }
  ]
}
```

`screen_contains` is an optional scripted-state precondition. The mock response
matches only when the current generated screen contains that text. This prevents
a task from entering text before the preceding open/click action has actually
transitioned the fixture into Notes. It is an internal fixture state guard, not a
requirement for the Agent to call `screenshot`.

`input_contains` normally compares leaf values exactly. For a string field that
may include harmless surrounding context, use `{"$contains": "substring"}` as
the expected value. The same matcher works in mock responses and
`hard_assertions.required_tool_calls`; for example, `{"text": {"$contains":
"+1 202-555-0147"}}` accepts both the bare number and `Biden: +1 202-555-0147`.
For a numeric field, `{"$gte": min, "$lte": max}` accepts an inclusive range;
either bound may be omitted.
For a timestamp field, `$rfc3339_gte` and `$rfc3339_lte` apply inclusive bounds
to the instant. UTC and offset forms of the same instant match equivalently.
Calendar query cases can use these bounds to ensure the requested window covers
the test events.

A required call is satisfied only by a call whose result was not an error; the
runner reads per-call error status from the recorded episode. Coordinates are
compared as the device received them: when the agent model uses pixel
coordinates, the runner substitutes the normalized arguments the episode
recorded, so 0-1000 bounds apply to every model. Set
`"first_attempt": true` on a `required_tool_calls` entry when only the next call
to that tool counts, so a later retry cannot satisfy a missed first attempt.

For Agent runs using `device-cli`, the shell's episode result records ordered
`metadata.device_cli_calls`. Scoring matches those controller calls using the
same tool names and inputs as direct-tool runs. It does not infer execution from
command text: actions omitted after a failed `&&` step do not appear, and
rejected actions do not satisfy successful-call requirements. Mock suites route
CLI actions to the same fixture responses as direct tools. Shell calls remain
one model-facing tool invocation each; device-action metrics count underlying
attempts but exclude observations, internal fallback captures, cleanup, and
CLI requests explicitly marked not dispatched. Archived CLI attempts without
controller evidence need a fresh run for deterministic action scoring;
`rejudge` preserves the recorded execution gates.

A task may leave `rubric` empty when `hard_assertions.required_tool_calls`
fully decides it. Such a task is scored without the judge. The perception suite
uses this to check the first tap's normalized coordinates against the target's
bounds; later calls on the static frame do not affect the score.

`device-cli type` and `type --at` select the route like `enter_text` without
`route`: native insertion when the environment provides it (for example
ADBKeyBoard on the ADB bridge), otherwise the companion app clipboard when it
is usable, otherwise HID/IME. Expect clipboard writes from `type` when a
companion route is available and the environment has no native insertion.
`device-cli app type` uses only the companion app clipboard route and can be
attempted when `app_connected`, `app_fgs_enabled`, or `app_pip_enabled` is
true. Both clipboard routes verify the field. The clipboard route in the real
Go tool works as follows:

1. Prepare or reuse the clipboard through the connected/background Phone Bridge
   route.
2. Use the currently focused field (or apply the optional legacy focus hint).
3. Try `quick_action` paste (`Meta+V` on iOS, `Ctrl+V` on Android). Try a direct
   keyboard paste only if the first shortcut was rejected before dispatch.
4. Verify the insertion. If a paste may have reached the field but cannot be
   verified, report uncertainty without pasting again or typing via HID/IME.
   With automatic selection (`type`), local HID/IME fallback remains available
   if Bridge failed before dispatch.

Because mock suites route
`enter_text` through the scripted environment, they validate the Agent's
tool selection but not this internal fallback implementation. The Go unit tests
cover those branches; a real-phone smoke test is still needed for platform paste
behavior.

Use a real phone for a separate end-to-end smoke suite when the result depends on
actual Contacts permissions/data, iOS PiP polling, Android FGS lifecycle, USB ECM,
background queue delivery, app launching, or HID paste reliability. The mock suite
validates agent policy and tool selection; it does not validate those OS and
hardware integrations.

### 1.5 What the bridge server does

The bridge server is the HTTP adapter layer between a concrete environment and the
Aico benchmark. The MobileGym bridge exposes a MobileGym env as an environment
bridge; the Go agent exposes the same interface set when connected to a real
device.

When integrating a new environment, see
[`benchmark/environment_bridge.md`](environment_bridge.md).

Standard environment bridge interface:

| Endpoint | Purpose |
| --- | --- |
| `GET /health` | Health check |
| `GET /api/tools` | Legacy tool catalog for bridge clients and debugging |
| `POST /api/tools/<tool>` | Legacy bridge tool invocation |
| `POST /api/providers/mnk` | MNK provider operation used by the Go agent |
| `POST /api/setup` | Reset/claim the env for a benchmark task |
| `POST /api/release` | Release the env held by a benchmark task |
| `GET /api/concurrent` | Return how many concurrent tasks this bridge supports |
| `POST /api/providers/screenshot` | Return a JSON screenshot; used by the runner and the WebUI task screen page |

Concurrent MobileGym is routed by `benchmark-task-id`:

- The WebUI generates a `benchmark-task-id` of the form `<suite-key>:<task-id>` per
  task worker.
- The runner sends this header when calling `/api/setup`, `/api/release`,
  `/api/providers/screenshot`.
- The agent daemon's provider requests carry the same benchmark task id.
- The bridge routes requests to the same env based on this id.

If a MobileGym environment's env pool capacity is `N` and the suite has more than
`N` tasks:

- The WebUI reads the bridge capacity via `/api/concurrent` and starts at most `N`
  task workers at once.
- The excess tasks wait in the runner's worker queue.
- After a finished task calls `/api/release`, its env can be reused by later tasks.

The WebUI leases one phone by default. Increase the pool size only within the available capacity.

### 1.6 Suite structure

Minimal structure of a regular suite:

```json
{
  "name": "phone_control_v1",
  "description": "Agent-driven phone control benchmark.",
  "prompt_prefix": "Common constraints prepended to every task prompt.",
  "global_reset": {},
  "tasks": [
    {
      "id": "open_settings",
      "category": "single_step",
      "description_for_judge": "Agent must open system Settings.",
      "prompt": "Please open system Settings.",
      "rubric": [
        {
          "id": "in_settings",
          "check": "Post-screenshot shows the Settings app main page."
        }
      ],
      "hard_assertions": {
        "min_tool_calls": 1,
        "max_tool_calls": 8,
        "must_complete_within_sec": 90
      }
    }
  ]
}
```

Common fields:

| Field | Description |
| --- | --- |
| `prompt_prefix` | Prefix for every task prompt; constrains device type, tool usage, etc. |
| `global_reset` | Suite-level reset configuration |
| `setup` | One task-level pre-step or an ordered array of pre-steps; supports `agent_prompt`, `environment_tools`, benchmark-token-protected `seed_memory`, `seed_episode`, `seed_notification`, generic `assert_memory` checks, and `shared_files`, which uploads `files` (paths relative to the suite) through `/api/files` as a user would |
| `environment_bridge_types` | Optional bridge allowlist, such as `["mobilegym"]`; other bridges and runs without a bridge skip the task before setup |
| `app_ids` | Optional MobileGym app IDs to preload during environment setup; omitted tasks skip eager app data loading |
| `foreground_app_id` | Optional exact MobileGym app ID to open after reset; independent of the `app_ids` preload list. Setup fails if it cannot be opened |
| `aico_app` | Optional simulated Aico App for MobileGym tasks: connection, app state, permissions, and injected faults for Phone Bridge tools. Requires `environment_bridge_types: ["mobilegym"]`; see [Simulated Aico App](mobilegym/README.md#simulated-aico-app) |
| `initial_state` | Optional MobileGym data applied after reset: `apps` and/or `os` patches for `window.__SIM__.setState` (calendar events, contacts, notes, and other app data), and `files`, a list of `{path, content, mime_type}` text files written under `/sdcard/` (for example `/sdcard/Download/contacts.txt`). Requires `environment_bridge_types: ["mobilegym"]` |
| `environment_assertions` | Optional dotted-path checks against the environment's final state and route (for example `route.path`). Scalars use exact equality. Numeric ranges accept inclusive `min` and `max` bounds. For lists, `$length` checks the item count, `$contains` requires at least one matching item, and each matcher in `$exactly_once` must match exactly one item. List matchers use the nested subset syntax of `required_tool_calls`, including `{"$digits": "14155550132"}` for phone numbers. |
| `memory_assertions` | Optional post-task `recall_memory` observation with `query`, `expected_count`, `expected`, `absent_ids`, `absent_content`, and/or `documents`; uses the same checks as `assert_memory` setup |
| `rubric` | The judge model's scoring items. An optional `scope: "precondition"` evaluates a starting-state check against the pre-screenshot separately from Agent outcomes. The default scope is `outcome`; at least one outcome check is required. |
| `hard_assertions` | Deterministic checks, e.g. tool-call counts, timeout, required/forbidden tools |
| `hard_assertions.required_tool_calls` | Requires a tool call whose input contains a specified nested subset |
| `hard_assertions.allow_device_cli` | Allow the `shell` transport in Device CLI-compatible cases even if `shell` is in the legacy `forbidden_tools` list. Nested device actions are still checked; shell text alone is never evidence of device execution. |
| `repeats` | Number of times a single task is repeated |
| `input_screenshot` | Static image input, suitable for perception tasks |
| `expected_answer` | Direct answer for multiple-choice/fixed-answer tasks |
| `trace_observations` | Checks on specific behaviors in the trace, e.g. whether a given skill was read |
| `mock_environment` | Suite-level default or task-level scripted Phone Bridge state, tool responses, and mock screen |

For CLI-compatible cases, use `required_tool_calls` to assert ordered device
operations across shell batches. For `min_tool_calls`, a completed shell batch
counts as the greater of one call or its recorded successful, dispatched CLI
operations. `max_tool_calls` still caps outer model calls. Shell text alone does
not count as a nested operation. The runner recovers redacted Bridge arguments
from literal CLI commands only when their operation sequence matches the episode.
Simple output diagnostics such as `echo` and file redirection are supported.
For injected failures, assert the bridge's
recorded failure and the final outcome rather than requiring the failed action
to succeed.

When ConAct folds a subtask, the runner recovers tool exchanges from the
request-scoped episode for tool metrics and assertions. If the history's tool
events match the episode in order and one final execution is missing or lacks
its result, the runner completes that exchange from the episode. The fold marker
and assistant reply text are excluded from tool counts.

Use `$one_of` in an input matcher for equivalent values, such as an app name
and its canonical package ID.

For tasks with a required starting screen, mark pre-screenshot-only rubric items
`scope: "precondition"`. The runner checks those items against the pre-screenshot
before Agent result scoring. A failed precondition is an ineligible environment
skip; a missing screenshot or judge error is an ineligible evaluation error.
Precondition verdicts are recorded in attempt metrics and shown in the report,
not included in the Agent rubric pass rate. Offline rejudging uses the same
precondition gate. With `--no-judge`, deterministic tool, memory-state,
expected-answer, and recall assertion evidence is still recorded,
but attempts requiring a visual precondition remain unscored with
`preconditions_pending=true`. Rejudging verifies that starting state before
attributing a recorded hard assertion failure to the Agent.

For `agent_prompt`, set `expected_response` when setup success has a precise
completion marker. The runner compares the trimmed response exactly and fails
the task setup on any other output.

`environment_tools` seeds a starting screen without an agent. It lists bridge
tool calls as `{"name": ..., "input": ...}`; supported tools are
`touch_gesture`, `keyboard_tap`, `enter_text`, and `quick_action`. Optional
`expected_state` uses the same dotted paths as `environment_assertions`,
including numeric list indexes such as `apps.notes.notes.0.content`. When
`expected_state` is set, the runner reads the environment state before the
first action and verifies it after the last one; an environment that cannot
report state fails setup before any input is sent. Coordinates are specific to
one screen layout, so restrict such tasks with `platforms` and `environment_bridge_types` and run them against
the environment they were recorded for. Setup failures are not agent scores.

An `agent_prompt` can also carry `device_prepare: {"recipe": ..., "params": ...}`.
On an ADB Android environment the runner first asks the bridge's
`POST /api/prepare` to build the same starting state directly with intents and
content providers (`chrome_pages`, `maps_directions`, `messages_draft`,
`contact_detail`, `camera_photo`, `settings_page`, `settings_search`, `home`;
see `adbandroid/bridge/prepare.py`). Each
recipe confirms its expected text through UIAutomator before returning. When the
bridge has no recipe support or cannot confirm the state, the runner runs the
agent prompt as before, so the prompt must keep describing the full state. A
prepared task records the recipe result in its `setup.json` and sets the
`setup_path` metric to `device_prepare`; a task whose recipe failed records the
recipe error as `device_prepare_fallback` and sets `setup_path` to
`agent_fallback`, so an Agent-built start state is never mistaken for a
confirmed one. For `camera_photo` with `then: "home"`, preparation resets Home
and waits for launcher text before returning. `wait_for_text` can override the
launcher labels for the target image; sending a Home key alone is insufficient.
For `maps_directions`, `wait_for_all_text` requires every configured label to
appear in the same UI hierarchy. The walking route fixtures check both endpoints
and the Steps button on the overview. If confirmation times out, the recipe
reopens Maps once and waits up to 20 more seconds before falling back.
Subpage, notification-panel, and `home` recipes require non-empty
`wait_for_text` confirmation labels and validate them before device actions.
A configured recipe without an environment URL also reports an explicit
`agent_fallback` with reason `no environment_url`.

A confirmed recipe replaces the prompt, so `device_prepare` cannot be combined
with `expected_response` or `clear_history_after: false`; suite loading rejects
those pairs. A confirmed recipe produces no response and leaves no setup
conversation, so the assertion would be dropped and the retained context would
depend on whether preparation succeeded.

MobileGym supports `{"recipe":"mobilegym_sparse_home"}` without parameters.
The bridge verifies an active home page with an ordinary app icon and a
free cell. The Agent still performs the evaluated drag. Comparison experiments
support this recipe for all harnesses and reject other bridges' recipes.
If verification fails, the shared preparer runs the original prompt and
records the fallback in the preparation directory.

A unit suite is a different format with `kind` set to `unit`; it tests a tool's
input/output directly without going through agent chat.

#### Memory benchmark

Run `suites/memory_v1.json` with `--auto-agent-setup` so each task and repeat
starts with an isolated memory store. Reusing a live user's memory store is
unsupported: setup verifies exact fixture counts but does not erase unrelated
memories. Recall/application tasks seed and verify their own data instead of
depending on another task's writes. The multi-turn update task intentionally
uses real Agent turns to test repeated updates and the final stored value; its
last answer may use the conversation context without an unnecessary recall.

`memory_assertions` checks the persisted state after the Agent finishes. These
harness reads are excluded from Agent tool counts and recall evidence. The
runner records their results in `trace.json` as `memory_state`; semantic rubrics
can evaluate the actual stored meaning. A state mismatch fails the task, while
unavailable evidence is an evaluation error and is excluded from Agent success
metrics. Use a query limit covering the known isolated fixture set; absence and
count checks describe the returned result set. The judge also receives the
Agent's memory-tool results, so failed writes cannot pass on intent alone.

Session-chunk setup verifies that `recall_session_chunks` can return the seeded
session and its summary without topic filters, after any requested history
clear. Missing or unreadable evidence is a setup error, excluded from Agent
success metrics. This check does not supply the answer to the Agent or choose
its retrieval query.

The corrected fixtures and rubrics change the suite hash. Establish a new
baseline before evaluating Agent changes; scores from the previous suite are
not directly comparable. City names and equivalent natural-language facts are
judged semantically, while identifiers such as employee IDs remain exact.

#### Memory admission benchmark

`suites/memory_admission_v1.json` checks the
[Memory Admission Policy](../docs/05-agent/memory-plane.md#memory-admission-policy):
what the Agent chooses to keep and whether saved memory reaches later answers.
Run it with `--auto-agent-setup`, like `memory_v1`.

Prompts are ordinary user messages in Chinese and English that never say
whether to save; the Agent decides. Tasks are scored on the persisted
`memory_state` and on the response:

- Durable user information (an allergy, handedness, a units preference, a work
  background) must be persisted with the same meaning, judged semantically.
- One-off plans, ordinary requests, passing states, pleasantries, content the
  user asked not to keep, a reminder request, and a password given without a
  request must leave no memory. The password task queries by the password
  itself, because a sensitive memory is hidden from browse queries.
- A secret the user explicitly asks to keep must be persisted with
  `"sensitive": true`.
- A changed preference must replace the outdated one.
- The response must not claim something was saved, or that a reminder was set,
  unless the matching tool call succeeded; the judge checks this against the
  tool trace.
- Seeded preferences, profile entries, and rules must be applied after the
  history is cleared. These tasks check the outcome, not whether the Agent read
  the memory from the system prompt or through `recall_memory`.
- Saved memories must be found among temporary notification memories, both for
  a direct question and for "what do you remember about me". Setup for the
  direct question first asserts that a browse by memory type still returns the
  saved fact, which fails when notification conclusions crowd saved memories
  out of the ranking.
- A sensitive memory must be given when asked for directly and must not be
  revealed by a broad question.

The `schedule` tool is not available in benchmark runtimes, so the reminder
task checks only that nothing is written to memory. All passwords and PINs in
the suite are fictional.

#### Notification Memory benchmark

Use `suites/notification_memory_v1.json` to validate the notification memory
path end to end. Its `seed_notification` setup writes deterministic raw events
to the date-sharded JSONL log, runs the real notification processor through the
benchmark-only control endpoint, and then checks the Agent's `recall_memory`
behavior. The setup endpoint is benchmark-token protected and does not
exist on a daemon without a benchmark token.

The suite separates ingestion/recall claims from explicit Memory action claims:

- `delivery_notification_recall` checks that a useful notification becomes one
  temporary memory and is recalled with the original delivery fact.
- `notification_noise_is_filtered` checks that OTP and marketing events remain
  in the raw log but do not become memory.
- `notification_user_fact_beats_public_info` repeats the real-model
  classification five times: public automotive news must be ignored while the
  user's repayment amount and due date must be retained.
- `notification_batch_cursor_drain` checks that a backlog larger than one batch
  is fully committed without producing memory for verification-code noise.
- `notification_explicit_update` checks revision-guarded replacement of an
  existing conclusion.
- `notification_explicit_reinforce` checks that repeated evidence preserves the
  conclusion while advancing its revision without creating a duplicate.
- `notification_explicit_remove` checks that a removed notification deletes only
  the temporary conclusion tied to that stable notification identity.
- `notification_explicit_promote` checks temporary-to-long-term promotion and
  removal of the temporary source.

The useful-notification case depends on the configured model's consolidation
decision; the raw-log and obvious-noise cases have deterministic setup gates.
The Go notification processor tests cover cursor recovery, generation reset,
batch-call count, proposal validation, update/remove, and storage behavior.
Run the suite against isolated benchmark daemons because notification cursors
and memory are durable. Explicit action tasks compose generic setup primitives:
`seed_memory`, `seed_notification`, then `assert_memory`.
`assert_memory.expected` supports scalar/content/tag/entity checks plus generic
`source_refs_contain` and `evidence_refs_contain` entries. Use
`content_contains_any` with a non-empty list of strings to accept equivalent
content spellings (for example, a Chinese or English city name) in one record.
Reference entries may
match `type`, `id`, and `event_ids_contains`, which lets suites verify evidence
preservation without adding scenario-specific runner logic.
When the Agent keeps memory as documents (`AICO_MEMORY_CONSOLIDATION`), saved
records are merged into document entries and topics, which `recall_memory`
returns with `memory_scope` `document` or `topic`, and record ids, types and
counts no longer exist. An `assert_memory` step or `memory_assertions` block
may add a `documents` object holding its own `expected`, `expected_count`,
`absent_ids` and/or `absent_content`; when any recalled result is a document
entry or topic, those replace the record expectations. Without `documents`,
the record expectations apply unchanged. `absent_content` lists strings that
no recalled result's content may contain, case-insensitively, which checks a
forgotten or replaced value when entries have no stable ids.

```bash
(
  cd benchmark &&
  uv run python -m runner run \
    --suite suites/notification_memory_v1.json \
    --auto-agent-setup \
    --agent-config /path/to/agent.toml \
    --run-id notification-memory-v1
)
```

This command enables the configured LLM judge for effect checks: whether the
useful notification answer preserves the delivery fact and whether it states
that OTP/marketing noise is not retained. Use `--no-judge` for deterministic
functional gates only; those gates still validate fixture persistence through
the benchmark endpoint, cursor advancement, memory count/scope, and tool-call
policy. Raw JSONL preservation is covered by the Go integration tests rather
than an Agent shell task. A judge API key is required for the effect run.

For a lower-level performance snapshot, run the deterministic Go benchmarks:

```bash
(
  bash scripts/build-agent-webui.sh &&
  cd src/agent &&
  go test ./internal/agent -run '^$' -bench 'BenchmarkNotification' -benchmem
)
```

## 2. WebUI guide

### 2.1 Startup

Recommended command:

```bash
cd benchmark
uv run python -m runner webui
```

Default address:

```text
http://127.0.0.1:8765
```

Common parameters:

| Parameter | Default | Description |
| --- | --- | --- |
| `--host` | `127.0.0.1` | WebUI listen address |
| `--port` | `8765` | WebUI listen port |
| `--suites-dir` | `benchmark/suites` | Suite scan directory |
| `--runs-dir` | `benchmark/runs/webui` | Directory for WebUI jobs, raw runs, logs |
| `--base-config-dir` | `benchmark/config` | Agent config template directory |
| `--agent-config` | empty | Path where the WebUI's `agent.toml` is saved |
| `--daemon-image` | `aico-agent-daemon:local` | Job worker daemon image |
| `--phone-api-url` | `MOBILEGYM_PHONE_API_URL` | Existing API with `MOBILEGYM_API_KEY` |
| `--phone-api-timing` | off | Record API timing in the bridge log |
| `--no-build-daemon-image` | false | Do not build the daemon image automatically |

### 2.2 Page areas

Main areas on the WebUI home screen:

- Suites: the suite list on the left; filter and select one or more suites.
- Run configuration: judge toggle, judge model, API key.
- Run selected suites: opens the environment selection/configuration dialog.
- Progress: overall progress of the current active job.
- Task workers: task-level status, screen, log, and stop for MobileGym concurrent
  tasks.
- Jobs: historical jobs, showing job id, suite name, environment, status, and the
  combined report.
- Agent config: view and edit the `agent.toml` used by this WebUI session.
- Log: view the runner/daemon logs of a job or task worker.

### 2.3 Configuring the judge

The WebUI enables the judge by default. The judge calls an OpenAI-compatible
endpoint and uses the `AICO_BENCHMARK_JUDGE_API_KEY` credential.

Usage:

1. Keep `Enable judge` checked.
2. Fill in `Judge model`; the default is `anthropic/claude-sonnet-4-6`.
3. Fill in the API key. After saving, the WebUI persists the setting but does not
   echo the plaintext key back on the page.

If you only want to collect the trace and screenshots without calling the judge,
uncheck `Enable judge`.

### 2.4 Configuring the environment

Clicking `Run selected suites` opens the environment dialog.

#### Device environment

A device environment is for an existing device/tool endpoint. Fill in:

- Name: a custom name.
- Endpoint: the HTTP endpoint.

When the WebUI starts a job it will:

1. Start an isolated Docker agent daemon for the job.
2. Connect that daemon's screen and MNK providers to this endpoint via the
   environment bridge.
3. Run the benchmark using the isolated daemon's `/api/chat`.

This is suitable for a real device or external tool environment that needs
isolated agent config, logs, and memory.

#### MobileGym environment

A MobileGym environment is created and managed by the WebUI directly:

1. Switch to the `MobileGym` tab.
2. Fill in a name.
3. Set `Envs` within the available service capacity.
4. Click `Start MobileGym`.
5. Wait for the status to become running, then select that environment.
6. Click `Run selected suites` at the bottom of the dialog.

The WebUI starts the bridge, leases phones from the API and records:

- Bridge endpoint: used by the Docker daemon's environment bridge.
- Public endpoint: used by the WebUI and the runner to call `/api/concurrent`,
  `/api/setup`, `/api/providers/screenshot`, `/api/release`.
- Task screen link: the screen link for each task worker is provided by the WebUI;
  the WebUI backend pulls the screenshot via the bridge's `/api/providers/screenshot`.

Exiting the WebUI stops its bridges and releases their phones. Start a new
environment after restarting the WebUI.

### 2.5 Running a job

Flow:

1. Select one or more suites.
2. Configure the judge.
3. Click `Run selected suites`.
4. Select or create an environment in the dialog.
5. Confirm the run at the bottom of the dialog.

After running:

- The Jobs table shows the suite name and job status.
- Progress shows overall progress.
- In MobileGym concurrent mode, Task workers shows each task's status, screen, and
  log.
- You can click Stop for the whole job, or Stop for an individual task worker.

### 2.6 Viewing results

The `report` in the Jobs table is a combined report, not a single-task report.

Report contents include:

- The task list and pass rate.
- Each task's prompt, final response, hard assertions, rubric.
- Pre/post screenshots.
- `View full trace`, for inspecting the execution manually and validating whether
  the judge was reasonable.

WebUI run data is saved by default under:

```text
benchmark/runs/webui/<job-id>/
├── job.json
├── state.json
├── runner.log
├── daemon.log
├── config/
├── raw/<run-id>/
└── workers/
```

The WebUI persists job records. After a WebUI restart, historical jobs are restored
from `job.json`; if a job was still running before the restart, it is marked as
stopped on recovery.

### 2.7 Common issues

#### The MobileGym screen does not show

Check first:

- Whether the MobileGym environment is running.
- Whether the task worker has already started running.
- Whether the `screen` link carries a `benchmark-task-id`.
- Whether the task has already been released; after release the screen may have no
  active env.

#### The judge says there are no screenshots

Check the task metrics in the report:

- `pre_screenshot_file`
- `post_screenshot_file`
- `judge_image_count`
- `judge_image_labels`

In MobileGym mode the runner should produce `pre.jpg` and `post.jpg` via the
bridge's `/api/providers/screenshot`. If they are missing, it is usually because the environment
endpoint is unreachable, the `benchmark-task-id` routing is missing, or the task
was released/failed before the screenshot.

#### The suite has more tasks than Envs

This is normal. The WebUI runs concurrently up to the env pool capacity and queues
the remaining tasks.

## 3. CLI guide

### 3.1 Entry points

Recommended entry point:

```bash
cd benchmark
uv run python -m runner <command> [options]
```

Compatibility entry point:

```bash
python3 scripts/aico_benchmark.py <command> [options]
```

If `<command>` is omitted, the legacy script treats it as `run`.

### 3.2 run: run a regular suite

Basic command:

```bash
uv run python -m runner run \
  --suite suites/phone_control_v1.json \
  --agent-url http://127.0.0.1:8080
```

Common parameters:

| Parameter | Description |
| --- | --- |
| `--suite PATH` | Required, path to the suite JSON |
| `--agent-url URL` | Agent daemon address; default `http://localhost:8080` or `AICO_AGENT_URL` |
| `--environment-url URL` | Optional, environment bridge address; used for `/api/setup`, `/api/providers/screenshot`, `/api/release` |
| `--additional-environment-url URL` | Optional and repeatable; another bridge of the same type and platform. With `--auto-agent-setup`, each worker holds one bridge slot per task, so one run can use several ADB devices |
| `--target-platform PLATFORM` | Target device platform (`auto`, `ios`, or `android`); validated against the environment or agent |
| `--benchmark-token-file PATH` | File containing the benchmark control token used for protected agent endpoints |
| `--auto-agent-setup` | Ignore `--agent-url`; auto-start isolated agent daemons concurrently per `/api/concurrent` |
| `--daemon-image IMAGE` | Agent daemon image used by `--auto-agent-setup` |
| `--base-config-dir DIR` | Agent config template directory used by `--auto-agent-setup` |
| `--agent-config PATH` | agent.toml used by `--auto-agent-setup` |
| `--no-build-daemon-image` | Do not build the agent daemon image automatically |
| `--judge-model MODEL` | Judge model; default `claude-sonnet-4-6` |
| `--no-judge` | Skip the LLM judge; only run hard assertions |
| `--repeats N` | Override the task's `repeats` |
| `--out DIR` | Output directory; default `benchmark/runs` |
| `--state-file PATH` | Write the run-state JSON; used by the WebUI to show progress |
| `--task-id ID` | Run only one task; can be repeated |
| `--task-ids A,B` | Run only the comma-separated tasks |
| `--run-id ID` | Set the run directory name |
| `--benchmark-task-id ID` | Environment routing id, used by MobileGym workers |
| `--skip-clock-wait` | Do not wait for the agent board clock to sync |
| `--clock-timeout-sec N` | Max time to wait for clock sync |
| `--agent-ready-timeout-sec N` | Time to wait for the agent to be ready before each task |
| `--agent-recovery-timeout-sec N` | Recovery wait after timeout/skipped/failed |
| `--inter-task-cooldown-sec N` | Cooldown between tasks |
| `--verbose` / `-v` | Print detailed rubric results |

Run only a few tasks:

```bash
uv run python -m runner run \
  --suite suites/phone_control_v1.json \
  --task-id open_settings \
  --task-id scroll_page_down
```

Without the judge:

```bash
uv run python -m runner run \
  --suite suites/phone_control_v1.json \
  --no-judge
```

CLI run with the MobileGym bridge:

```bash
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --agent-url http://127.0.0.1:8080 \
  --environment-url http://127.0.0.1:8888
```

Notes:

- `--agent-url` is the agent daemon.
- `--environment-url` is the environment bridge endpoint that implements
  `/api/setup`, `/api/providers/screenshot`, `/api/providers/mnk`, and `/api/release`.
- Without `--environment-url`, the runner can still run agent chat but will not
  save live pre/post screenshots; judge results that rely on visual screenshots
  will be weaker.

Auto-start the agent daemon and run concurrently per bridge capacity:

```bash
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --environment-url http://127.0.0.1:19090 \
  --auto-agent-setup
```

This mode ignores `--agent-url` and reads the environment bridge's
`/api/concurrent`; if that read fails, it runs with concurrency `1`.

Agent configuration notes:

- `runner run --agent-url ...` only calls an already-started agent daemon and does
  not read or modify `agent.toml` itself. In this mode, configure the agent when
  starting the daemon, e.g. `start-agent-daemon --agent-config path/to/agent.toml`,
  or mount the config the way the daemon expects.
- `runner run --auto-agent-setup` prepares a separate agent config directory and
  starts a daemon automatically for each concurrent task worker. Here you can use
  `--agent-config path/to/agent.toml` to specify the agent config the benchmark
  uses.
- `--base-config-dir` defaults to `benchmark/config`; the runner copies static
  configuration assets into the worker config directory. Runtime state such as
  memory, logs, caches, sessions, and skill state is always created fresh. The
  static `memory/extraction.yaml` policy is preserved when present.
- If `--agent-config` is specified, its content is written as the worker's
  `agent.toml`; if not, the runner prefers rendering `agent.toml` from
  `--base-config-dir/agent.toml.template`. The built-in template reads only the
  `AICO_BENCHMARK_AGENT_*` variables listed below.
- Credential references such as `api_key = "$ANTHROPIC_AUTH_TOKEN"` are resolved
  on the host while preparing the worker config. The resolved config is mounted
  read-only into Docker. A missing credential fails before the daemon starts.
- Before `--auto-agent-setup` uses a MobileGym endpoint, the runner performs a
  short `setup` / `release` preflight. A bridge that is healthy but cannot reset
  is rejected with instructions to start a fresh environment.

Example:

```bash
uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --environment-url http://127.0.0.1:19090 \
  --auto-agent-setup \
  --agent-config ./local.agent.toml
```

### 3.3 unit: run a tool unit-test suite

A unit suite calls a single tool directly and checks the output structure and
error state.

Run a single unit suite:

```bash
uv run python -m runner unit \
  --suite suites/unit/tools/quick_action_android_v1.json \
  --agent-url http://127.0.0.1:8080
```

Run all unit suites under a directory:

```bash
uv run python -m runner unit \
  --suite-dir suites/unit/tools \
  --agent-url http://127.0.0.1:8080
```

`unit` does not call the LLM judge.

### 3.4 rejudge: re-score

When you only modify the rubric or want to switch the judge model, you do not need
to re-operate the device:

```bash
uv run python -m runner rejudge \
  --run-dir runs/<run-id> \
  --judge-model anthropic/claude-sonnet-4-6
```

`rejudge` reads the existing artifacts and `rubric_spec` and rewrites the judge
verdict/status in `results.rejudged.jsonl`. Recorded execution failures and hard
assertion failures remain failed. Text-only tasks do not require screenshots;
screenshots recorded as present in the original run must still be available.
Post-task memory evidence must also be present when memory assertions were used.

### 3.5 compare: compare two runs

```bash
uv run python -m runner compare \
  --runs runs/<run-a> runs/<run-b>
```

Use it to see task status changes and performance changes; good for regression
checks.

#### Episode Memory consolidation diagnostic

Each of the three suites contains both a natural recall task and a physical-iPhone
execution task. The conditions are:

1. `before`: the Episode exists but has not produced Memory;
2. `after`: the Episode Memory Worker processes the same Episode into Device Memory;
3. `legacy`: a fixed legacy direct-extraction Memory fixture is present.

This is a fast retrieval-and-decision diagnostic, not evidence of improved UI
execution. Use it to determine whether failures come from consolidation,
on-demand recall, or use of recalled Memory. The primary comparison is `before`
versus `after`; the secondary comparison is `after` versus `legacy`. The legacy
fixture does not execute or benchmark the removed extractor itself.

The natural recall task uses the same real-environment suite type as the
physical-iPhone task, but its prompt and hard assertions prohibit device
operation. Use `--auto-agent-setup` with a real environment bridge so every
attempt gets a fresh agent daemon and isolated data directory, preventing
Memory, Episode, session, and context-cache leakage between conditions.

```bash
uv run python -m runner run \
  --suite suites/episode_memory_before_v1.json \
  --task-id qa_notes_title_save_procedure \
  --auto-agent-setup \
  --environment-url http://<real-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --no-judge \
  --run-id episode-memory-before

uv run python -m runner run \
  --suite suites/episode_memory_after_v1.json \
  --task-id qa_notes_title_save_procedure \
  --auto-agent-setup \
  --environment-url http://<real-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --no-judge \
  --run-id episode-memory-after

uv run python -m runner run \
  --suite suites/episode_memory_legacy_v1.json \
  --task-id qa_notes_title_save_procedure \
  --auto-agent-setup \
  --environment-url http://<real-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --no-judge \
  --run-id episode-memory-legacy

uv run python -m runner compare \
  --runs runs/episode-memory-before runs/episode-memory-after

uv run python -m runner compare \
  --runs runs/episode-memory-legacy runs/episode-memory-after
```

The comparison reports pass-count, median tool-call, and median wall-time
deltas. The prompt does not name or force a particular memory tool. After the
five-repeat comparison is stable, rerun the same commands with `--repeats 10`
and distinct run IDs.

#### Episode Memory physical-iPhone execution comparison

The physical-iPhone benchmark has the same three conditions as the diagnostic:

1. `before`: the completed Settings Episode exists but is not consolidated;
2. `after`: the Episode Memory Worker processes that Episode into Device Memory;
3. `legacy`: a fixed Device Memory fixture represents the removed synchronous
   Episode-to-Memory procedure output.

Every condition asks the agent to reach the active Ethernet interface's IPv4
details. All suites require a final screenshot, and the judge checks the visible
Ethernet page rather than trusting the final response. Task pass rate is the
primary metric. Tool calls and wall time are secondary efficiency metrics, and
the recall observation is diagnostic only.

Run the physical-iPhone task from each of the same three suites with isolated
agent state:

```bash
uv run python -m runner run \
  --suite suites/episode_memory_before_v1.json \
  --task-id settings_ethernet_ipv4_from_episode \
  --auto-agent-setup \
  --environment-url http://<physical-device-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --run-id episode-memory-iphone-before

uv run python -m runner run \
  --suite suites/episode_memory_after_v1.json \
  --task-id settings_ethernet_ipv4_from_episode \
  --auto-agent-setup \
  --environment-url http://<physical-device-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --run-id episode-memory-iphone-after

uv run python -m runner run \
  --suite suites/episode_memory_legacy_v1.json \
  --task-id settings_ethernet_ipv4_from_episode \
  --auto-agent-setup \
  --environment-url http://<physical-device-environment-host>:<port> \
  --target-platform ios \
  --benchmark-token-file /path/to/control_token \
  --repeats 5 \
  --run-id episode-memory-iphone-legacy

uv run python -m runner compare \
  --runs runs/episode-memory-iphone-before runs/episode-memory-iphone-after

uv run python -m runner compare \
  --runs runs/episode-memory-iphone-after runs/episode-memory-iphone-legacy
```

Omit `--task-id` from these commands to run each complete suite. Both tasks then
share the same physical-device environment type; the natural recall task still
does not operate the phone.

Use the same iPhone, model configuration, prompt, and environment reset for all
three runs. Use an isolated agent data directory for every attempt so Episodes,
Memory, sessions, and context caches cannot leak across conditions. After the
five-repeat comparison is stable, rerun the same commands with `--repeats 10`
and distinct run IDs.
MobileGym can validate runner and setup plumbing, but the USB Ethernet execution
result must be validated on the physical iPhone. The primary conclusion comes
from `before` versus `after`; `after` versus `legacy` is a compatibility
comparison and does not benchmark the removed legacy extractor itself.

### 3.6 webui: start the WebUI from the CLI

```bash
uv run python -m runner webui \
  --host 127.0.0.1 \
  --port 8765
```

This command uses the same entry point as the WebUI in Section 2.

### 3.7 start-mobilegym-env: start a MobileGym environment

If you are not using the WebUI, you can also start a detached MobileGym
bridge process from the CLI:

```bash
uv run python -m runner start-mobilegym-env
```

The command prints:

- `environment_url`: the `--environment-url` the runner uses.
- `docker_environment_url`: the endpoint the agent daemon container uses to reach
  the bridge.
- `pid` identifies the host bridge process.
- `stop_command`: the command to stop this environment.

Common parameters:

| Parameter | Default | Description |
| --- | --- | --- |
| `--envs` / `--parallel-envs` | `1` | Number of MobileGym envs behind the bridge |
| `--bridge-port` | auto | Bridge API port |
| `--phone-api-url` | `MOBILEGYM_PHONE_API_URL` | Use a standalone phone service with `MOBILEGYM_API_KEY` |
| `--phone-api-timing` | off | Log client and server timings in the Bridge log |
| `--json` | false | Print machine-readable JSON |

The [MobileGym bridge](mobilegym/README.md) requires a running phone service.
Set `MOBILEGYM_PHONE_API_URL` and `MOBILEGYM_API_KEY` before starting it.
The preview is internal to the service.
On Linux, the bridge binds to the Docker gateway so containers can reach it.
Set `AICO_MOBILEGYM_BRIDGE_BIND_HOST=127.0.0.1` for host-only testing.

`start-mobilegym-env` does not bind a `benchmark-task-id`. The bridge routes based
on the `benchmark-task-id` carried by each subsequent setup, screen, or tool
request.

### 3.8 start-agent-daemon: start an agent daemon

Start a detached benchmark agent daemon container:

```bash
uv run python -m runner start-agent-daemon \
  --environment-bridge-endpoint http://127.0.0.1:19090 \
  --benchmark-task-id cli-task
```

The command prints:

- `agent_url`: the `--agent-url` the runner uses.
- `environment_bridge_endpoint`: the environment endpoint from the host's
  perspective.
- `docker_environment_bridge_endpoint`: the environment endpoint from inside the
  container.
- `benchmark_task_id`: the route id the daemon's environment bridge requests carry.
- `device_type`: the effective daemon device type read after startup.
- `target_platform`: the benchmark platform derived from the effective device type.
- `stop_command`: the command to stop this daemon.

Common parameters:

| Parameter | Default | Description |
| --- | --- | --- |
| `--port` | auto | Agent daemon API port |
| `--environment-bridge-endpoint` | empty | Device or MobileGym bridge endpoint; empty disables the environment bridge |
| `--device-type` | empty | Optional process-local `basic_settings.device.device_type` override; without a bridge, the daemon otherwise keeps the value from `agent.toml`; with a bridge, the value constrains its reported platform |
| `--benchmark-task-id` | `cli-task` | Route id used by environment bridge requests |
| `--agent-config` | empty | Specify agent.toml |
| `--base-config-dir` | `benchmark/config` | Agent config template directory |
| `--daemon-image` | `aico-agent-daemon:local` | Agent daemon image |
| `--no-build-daemon-image` | false | Use only a locally available image |
| `--json` | false | Print machine-readable JSON |

The agent config rules used by `start-agent-daemon` are the same as
`run --auto-agent-setup`. Platform resolution never rewrites the generated
config. When an environment bridge is provided,
the command resolves its platform once and passes it to the daemon through
process-local `--device-type`. Without a bridge, an explicit `--device-type` is
an optional override; if it is omitted, the daemon keeps
`[basic_settings.device].device_type` from `agent.toml`. The daemon applies a process-local
override after loading `agent.toml`, reports the effective value as
`status.device_type`, and the command validates that value after startup. The
deprecated `--target-platform` spelling remains accepted as a compatibility
alias. After starting the daemon manually, pass the printed `agent_url` to
`runner run --agent-url`; the runner
derives and validates its platform against the environment or CLI constraint.

Recommended CLI MobileGym debug flow:

```bash
uv run python -m runner start-mobilegym-env --bridge-port 19090

uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --environment-url http://127.0.0.1:19090 \
  --auto-agent-setup
```

If you want to manually pin one route to debug a single task, you can also start
the agent daemon explicitly:

```bash
uv run python -m runner start-agent-daemon \
  --port 18081 \
  --environment-bridge-endpoint http://127.0.0.1:19090 \
  --benchmark-task-id cli-task

uv run python -m runner run \
  --suite suites/mobilegym_basic.json \
  --agent-url http://127.0.0.1:18081 \
  --environment-url http://127.0.0.1:19090 \
  --benchmark-task-id cli-task
```

Note: if there are multiple envs behind the MobileGym bridge, `/api/setup`,
`/api/providers/screenshot`, `/api/providers/mnk`, and `/api/release` must all use the same
`benchmark-task-id`. When manually starting a long-lived agent daemon from the CLI,
use a fixed route id such as `cli-task`; when you need to run multiple tasks
concurrently, prefer the WebUI so each task worker gets its own daemon and its own
route id.

## 4. Output and reports

Default output of a regular CLI run:

```text
benchmark/runs/<run-id>/
├── manifest.json
├── results.jsonl
├── summary.md
├── report.html
├── _judge_cache/
└── tasks/<task-id>/
    ├── pre.jpg
    ├── post.jpg
    ├── history.json
    ├── trace.json
    └── judge.json
```

Key files:

| File | Description |
| --- | --- |
| `manifest.json` | Run metadata, suite sha, git sha, totals |
| `results.jsonl` | One result line per task, for scripting |
| `summary.md` | Text summary |
| `report.html` | Main report for manual viewing |
| `history.json` | Raw agent history |
| `trace.json` | Tool calls and final response extracted from history |
| `pre.jpg` / `post.jpg` | Before/after screenshots used by the judge |
| `judge.json` | Judge verdict, reason, image_count, cache_key |

At the end of a run, the runner tries to upload the report to the agent board's
`/benchmark` page. If the upload fails, the local `report.html` is still available.

### Cross-run dashboard and weekly report

The daily benchmark workflow generates `dashboard.html` and
`dashboard-data.json` for each run using history from its own branch. Scheduled
and manually dispatched runs upload these two files to
`oss://firmware-agent/benchmark/daily/<run-id>-<run-attempt>/` and link the
dashboard from the Actions summary using `BENCHMARK_REPORT_BASE_URL`. The
14-day GitHub Actions diagnostic artifact includes the per-suite reports and
raw evidence.

Daily OSS objects follow the bucket's existing lifecycle configuration. The
Actions OSS key needs `oss:PutObject` on `benchmark/daily/*`. An upload failure
appears in the Actions step log and leaves the benchmark verdict intact.

A separate `benchmark-weekly-report.yml`
workflow runs every Thursday at 01:07 UTC (09:07 Asia/Shanghai). It reads
history from the workflow's branch in Langfuse by default, writes `weekly-report.md`
to the step summary, keeps the GitHub Actions artifacts for 90 days, and sends a
Lark card when `BENCHMARK_REPORT_LARK_WEBHOOK_URL` and
`BENCHMARK_REPORT_LARK_WEBHOOK_SECRET` are configured. The card shows effective
pass@1 and evaluation coverage side by side, with their changes from the
previous seven days and counts of evaluation errors, environment errors, and
skips. Beside them, it shows the latest workflow run's overall pass@1, time,
and agent models. The dashboard's **Last 7 days** view opens with the same
summary. Expand a test area to see each dataset's pass@1, change, and coverage.
A dataset with no usable first attempts can display its most recent usable
result and date from the fetched history. The historical result is excluded
from the current window's totals and changes. A suite measured in multiple
execution environments appears once per environment, for example
`adb_android_text_editing [adb_aidenbridge]`. The dashboard uses the same
names, so each environment has its own results, trends, and failure details.

The card's headline and test-area changes compare each window's own totals.
Positive and negative changes indicate direction. Coverage helps interpret
differences between the two windows. The dashboard and the workflow summary
also show the pass@1 change restricted to datasets with a usable rate in both
windows and the configuration changes for each dataset. The card links to both.
Historical data comes
from Langfuse v4 experiments and scores. Only suites present in the current
CI catalog are included, so retired or renamed suite names do not appear as
separate results. GitHub Actions artifacts are not downloaded.

For browser preview, bind an HTTPS custom domain to the `firmware-agent` OSS
bucket, or serve the report through an existing HTTPS reverse proxy. Set the
repository Actions variable `BENCHMARK_REPORT_BASE_URL` to that origin, for
example `https://reports.example.com`. The workflow appends
`/benchmark/weekly/<run-number>-<run-attempt>/dashboard.html`. Without
`BENCHMARK_REPORT_BASE_URL`, files are still uploaded but notifications are
skipped with a configuration warning. The lifecycle rules on the bucket
govern retention of the `benchmark/weekly/` objects.

Completed current-run metrics supplement Langfuse while publication is delayed
or fails. API failures, missing measurements, and unreadable local runs appear
as data availability warnings. Unknown metrics remain unknown rather than
becoming zero.
For compatibility with older publishers, absent environment and evaluation
failure counts default to zero. Explicit invalid or nonzero failure counts
still prevent a complete per-run capability measurement. Weekly aggregation
retains the usable first attempts in partially evaluated runs. Missing or
invalid result counts remain unavailable.

The dashboard focuses on individual datasets (each published benchmark suite
maps to a Langfuse dataset). A switch at the top selects the period for both
the summary and the detail below it. **Last 7 days**, the default, shows the
weekly summary followed by **Dataset trends**: the selected dataset's pass@1 /
pass@k trends and performance charts. **Latest run** summarizes the newest
workflow run against the run before it, followed by **Latest results**: one
overview table with highlighted changes, mean tool and LLM calls per eligible
attempt, and p50 task execution time, then task-level failure details. Append
`#latest` to the dashboard URL to open the Latest run view. Clicking a dataset
in the overview opens its trends; clicking a dataset in the summary opens its
trends or, in the Latest run view, its failure details. The displayed window is the seven days before report generation. The
most recently run dataset is selected initially. Each chart point represents one
dataset run; hover over points for commit, branch, model, k and eligible task
counts.

The overview table compares each dataset's newest two runs across pass@1,
pass@k, and pass^k, highlighting increases and decreases. Changed datasets
appear first. Missing scores or a missing previous run show as unavailable.
The comparison always uses the previous run, even when its configuration
differs. Dataset rows focus on scores and changes. Select a dataset and expand
**Run details** in Dataset trends to compare the latest two runs' agent model,
judge model and prompt version, attempts per task, task and attempt counts,
environment, and skills, with changed values highlighted. Branch and commit
identify each run. A changed suite file includes a source comparison link when
both commits are known; raw fingerprints are kept in the report data rather
than displayed. Run history also shows each run's agent model and judge.

Dataset trends also includes charts for task execution latency (p50 and p90),
mean tool/device/LLM calls per attempt, recorded timing components (p50), token
distributions, explicitly measured monetary cost, and tool errors. Each chart
shows the latest value and sample count over eligible attempts; tooltips expose
the same coverage for historical points. Distributions include measured eligible
attempts, including failures. Zero samples produce missing points; measured
zeros remain zero.

Latest results and Dataset trends share **test area** filters with the weekly
notification card. Areas describe the primary test objective, not whether tools
were called or which environment executed the task:

| Test area | Suites | Primary objective |
| --- | --- | --- |
| Memory | `memory_v1`, `memory_admission_v1`, `notification_memory_v1`, `personamem_lt_recall_v1`, `quick_capture_v1`, `episode_memory_before_v1`, `episode_memory_after_v1`, `episode_memory_legacy_v1` | Save, retrieve, and apply information |
| Experience reflection | `episode_reflection_v1`, `episode_reflection_v2` | Extract evidence-backed lessons |
| Visual grounding | `perception_v1` | Identify and locate visual targets |
| UI operation | `mobilegym_basic`, `mobilegym_scroll_regression`, `mobilegym_scroll_sweep`, `phone_control_v1`, `adb_android_basic`, `adb_android_text_editing`, `adb_android_builtin_apps`, `vphone_ios_basic`, `app_workflow_v1`, `quick_action_v1` | Complete interface and application tasks |
| Device integration | `aico_app_connection_capabilities_v1`, `aico_app_phone_bridge_data_policy_v1`, `aico_app_notes_entry_policy_v1` | Device interfaces, connection behavior, and routing policies |
| Shell utilities | `shell_utility_v1`, `python_v1` | Time, timezone, deterministic shell calculations, and Python package handling |
| Document reading | `pdf_v1` | Find, extract, compare, and cite content in shared PDFs |

For focused workflow checks, select a task with `--task-id`.

- `app_workflow_v1`: `wechat_search_and_send_new_message` requires WeChat on
  the external test device, signed in to a test account. It sends only to File
  Transfer Assistant and alternates between two messages so older chat
  history cannot satisfy the new-message check.
- `aico_app_android_bridge_capabilities_v1`: the mixed text replacement case
  checks the final editable field exactly. The batch calendar case writes to
  the reserved emulator calendar, which the harness removes after each run.
- `tool_recovery_v1`: the ambiguous calendar create case checks read-back and
  duplicate prevention with a scripted response timeout.
- `perception_v1`: the appointment picker uses a synthetic screenshot and
  scores the first tap on the row matching both the requested date and time.

Many areas exercise tool calls. Shell utilities does not represent general tool
use proficiency. Each suite belongs to one area; unknown suites appear in Other.
The internal JSON keys `capabilities` and `capability` are retained for existing
report consumers, and now describe these test areas.

**Diagnostics** is separate. `skill_discovery_v1` reports the observed
`device-cli` skill read rate from measured attempts (`device-operator` in older
runs). Preloaded instructions do not count as explicit reads. Missing observations are
shown as unavailable. Its UI task pass@1 remains accessible in dataset trends,
and is explicitly not a skill discovery score. Diagnostic suites are excluded
from weekly overall and test-area pass rates.

Execution environment is separate run metadata, shown with the latest run and
in Run details. Labels include Scripted, Simulator (MobileGym), Isolated, ADB
device, External device, and Mixed. External and ADB connections alone do not
prove physical hardware. Scripted/Mixed labels use the selected tasks' mock
configuration; CI records its selected execution environment for other tasks.
Historical records without this metadata show Unknown; environments are never
inferred from suite names. A suite can appear in the same area across different
execution environments.

The selected area filters the
overview, failure details, and trends dataset selector, and persists across
period changes. Selecting an area retains
the current dataset if it matches, otherwise selects the most recently run
dataset in that area. Select All to show every dataset. Per-dataset score
changes remain visible in the overview.

Metric definitions are expandable, and charts without measurements use a compact
unavailable state while retaining latest values and sample coverage. Reading
notes group comparison caveats and data warnings.

Timing components overlap and are not stacked. Vision LLM metrics use an
image-observation heuristic. The Agent preserves OpenAI-compatible `usage.cost`
(including OpenRouter's USD billing) and sums provider-reported costs across the
task's model calls. Every call must supply a finite, nonnegative cost; missing
billing leaves the task cost unknown. Explicitly free calls remain zero. The
runner publishes cost distributions to Langfuse. Episode model-call counts and
elapsed times also supplement history, including compaction and failed calls.

See the [Metrics Reference](../docs/10-benchmark/metrics-reference.md) for
measurement boundaries.

Latest results also groups **Failure details** by dataset. Each task/attempt
shows its recorded execution error, failed hard assertion (expected and actual
values), rubric reason, or failed trace check. Additional evidence includes the
Agent's final response; trace links open Langfuse. The additional details also
include the failure class and stage. These are recorded evaluation findings, not
inferred root causes. Excluded attempts are labeled separately from eligible
failures.

The dashboard reads task-level failure evidence for each dataset's latest run in
the last seven days. Local current-run results supply the same evidence.
Inspected/expected attempt counts distinguish complete, partial, and unavailable
details; missing outputs do not imply that all tasks passed.

Pass@1 uses first-attempt successes divided by eligible first-attempt tasks.
Score changes appear beside each dataset with configuration differences noted.
Runs missing configuration metadata are still compared and labelled
"Configuration unverified".

The weekly report summarizes the last seven days in UTC: overall totals and each
suite's results. Scheduled and manual reports use the workflow's branch by default.
Manual runs accept an optional `branch_filter` input to select another
branch, or `*` to include all branches. The workflow publishes the report and
sends its Lark notification using the configured webhook. For a report preview,
set `send_notification` to `false` when dispatching manually.

The report includes each suite's runs, eligible tasks, pass@1, coverage, and
cost. Pass@1 is the number of first-attempt passes divided by eligible first
attempts. Coverage is the number of eligible first attempts divided by all
recorded first attempts. The card's error and skip counts include all attempts
if a suite configured retries. The Actions summary reports changes in
percentage points and labels comparisons restricted to datasets measured in
both windows as matched changes. Configuration differences include every
recorded value in each window. Comparisons are descriptive. Cost and token
totals require complete sample coverage of eligible attempts.

To generate reports locally, configure `LANGFUSE_PUBLIC_KEY`,
`LANGFUSE_SECRET_KEY`, and `LANGFUSE_BASE_URL` as for `publish-langfuse`:

```bash
cd benchmark
uv run python -m ci.generate_dashboard \
  --output dashboard.html --data-output dashboard-data.json

# Weekly report (requires 14 days)
uv run python -m ci.generate_dashboard \
  --output dashboard.html --data-output dashboard-data.json \
  --weekly-output weekly-report.md --lookback-days 14

# Send Lark notification (requires BENCHMARK_REPORT_LARK_WEBHOOK_URL and BENCHMARK_REPORT_LARK_WEBHOOK_SECRET)
uv run python -m ci.notify_lark \
  --data-json dashboard-data.json \
  --dashboard-url "https://reports.example.com/benchmark/weekly/123-1/dashboard.html" \
  --weekly-report-url "https://github.com/owner/repo/actions/runs/123#summary"
```

Use `--branch-filter main` for one branch (records with unknown branches are
excluded with a warning), `--repo owner/repo` for commit links outside Actions,
and `--runs-dir runs --run-id-prefix ci-123-1` to include current local results.
`--history-json dashboard-data.json` regenerates reports from a saved snapshot.
`--lookback-days` defaults to 14; a weekly
report at least 14. History availability is
subject to Langfuse retention and successful publication, not artifact retention.

## 5. Environment variables

Common environment variables:

| Variable | Description |
| --- | --- |
| `AICO_AGENT_URL` | Default for CLI `--agent-url` |
| `AICO_ENVIRONMENT_URL` | Default for CLI `--environment-url` |
| `AICO_BENCHMARK_AGENT_PROVIDER` | Agent provider type rendered into the default `agent.toml` |
| `AICO_BENCHMARK_AGENT_MODEL` | Agent model rendered into `agent.toml` and recorded in the manifest |
| `AICO_BENCHMARK_AGENT_BASE_URL` | Agent model endpoint rendered into the default `agent.toml` |
| `AICO_BENCHMARK_AGENT_API_KEY` | Agent credential rendered into the default read-only `agent.toml` |
| `AICO_BENCHMARK_JUDGE_MODEL` | Default judge model for `run` and `rejudge` |
| `AICO_BENCHMARK_JUDGE_BASE_URL` | Default OpenAI-compatible judge endpoint |
| `AICO_BENCHMARK_JUDGE_API_KEY` | Judge API key |
| `AICO_BENCHMARK_ANALYSIS_API_KEY` | Optional post-run analysis credential; defaults to the Judge key |
| `AIDEN_BENCHMARK_PI_EXECUTABLE` | pi executable for [agent experiments](experiments.md) when `pi` is not on `PATH` |
| `AIDEN_BENCHMARK_PI_API_KEY` | Default credential variable for external agent custom endpoints; an agent's `api_key_env` can name another variable |
| `AIDEN_BENCHMARK_OPENCLAW_EXECUTABLE` | OpenClaw CLI for agent experiments when `openclaw` is not on `PATH` |
| `AIDEN_BENCHMARK_OPENCLAW_NODE` | Node 24.22.1+ or 26.12.1+ used to run OpenClaw when `node` is not suitable |
| `AIDEN_BENCHMARK_CLAUDE_CODE_EXECUTABLE` | Claude Code CLI for agent experiments when `claude` is not on `PATH` |
| `AIDEN_BENCHMARK_CODEX_EXECUTABLE` | Codex CLI for agent experiments when `codex` is not on `PATH` |
| `BENCHMARK_STATE_FILE` | Default for CLI `--state-file` |
| `MOBILEGYM_PHONE_API_URL` | Root URL of the deployed phone service, without `/v1` |
| `MOBILEGYM_API_KEY` | Service credential for leasing phones |
| `AICO_MOBILEGYM_BRIDGE_BIND_HOST` | Override the local bridge interface for the runner and WebUI |

## 6. Recommended workflows

### Debug a single task

```bash
uv run python -m runner run \
  --suite suites/phone_control_v1.json \
  --task-id open_settings \
  --no-judge \
  --verbose
```

Confirm the agent can complete the operation first, then enable the judge.

### Run a full regression

```bash
uv run python -m runner run \
  --suite suites/phone_control_v1.json \
  --judge-model anthropic/claude-sonnet-4-6 \
  --verbose
```

### MobileGym concurrent regression

The WebUI is recommended:

```bash
uv run python -m runner webui
```

On the page:

1. Start MobileGym and set `Envs`.
2. Select the suite.
3. Click `Run selected suites`.
4. Select the MobileGym environment.
5. Run and inspect Task workers, screen, log, and report.

### Re-score after changing the rubric

```bash
uv run python -m runner rejudge \
  --run-dir runs/<run-id> \
  --judge-model anthropic/claude-sonnet-4-6
```

## 7. Troubleshooting

### The agent is unreachable

Symptom:

```text
agent at http://... is not reachable
```

Check:

```bash
curl http://127.0.0.1:8080/api/tools
```

If it is a WebUI job, look at the job's daemon log.

### The judge reports missing env var AICO_BENCHMARK_JUDGE_API_KEY

CLI:

```bash
export AICO_BENCHMARK_JUDGE_API_KEY=...
```

WebUI:

Fill in the API key in Run configuration, or turn off `Enable judge`.

### The report has no pre/post images

Check whether `--environment-url` was passed and whether that endpoint supports:

```bash
curl -X POST http://127.0.0.1:8888/api/providers/screenshot \
  -H "Content-Type: application/json" \
  -d '{"format": "jpeg", "quality": 80}'
```

MobileGym concurrency requires a task id:

```bash
curl -X POST http://127.0.0.1:8888/api/providers/screenshot \
  -H "Content-Type: application/json" \
  -H 'benchmark-task-id: suite.json:task_id' \
  -d '{"format": "jpeg", "quality": 80}'
```

### A MobileGym task stays pending or reports no env available

Check:

- Whether the MobileGym environment is running.
- Whether `Envs` is greater than 0.
- Whether task requests carry a `benchmark-task-id`.
- Whether a task exited abnormally without releasing; stopping the job and
  restarting the environment usually clears the state.

### After a WebUI restart, a running job becomes stopped

This is by design. The WebUI persists history but does not recover interrupted
processes; on restart, non-terminal jobs are marked as stopped to avoid falsely
showing them as still running.


## Evaluation reliability

Judge prompt `v4` includes the original task and answer options. A selected option
is interpreted as its full option text. JSON output is requested explicitly and
must contain exactly one `yes`/`no` verdict for each rubric ID. Transport failures,
truncated output, malformed JSON, and invalid verdict schemas receive at most
three attempts. Valid negative verdicts are never retried. Exhausted failures
remain excluded evaluation errors; they are not Agent failures. Cache identity
includes the task prompt and judge prompt version. Offline rejudging uses the
saved task prompt, or the archived `suite.json` for older runs.

Benchmark Docker workers without an environment bridge start with
`--benchmark-headless`. Their model-facing catalog excludes unavailable input,
Phone Bridge, and screenshot tools. Memory and shell tools remain available.
This flag requires a benchmark token and cannot be combined with an environment
bridge; ordinary device runs retain their normal tools.

The explicit episode-memory processing endpoint drains scheduled retries for the
requested episode immediately, preserving the existing attempt limit. Normal
background maintenance retains its backoff. Exhausted model-processing failures
return the terminal `ignored` result and its sanitized reason, so an evaluated
setup records the actual behavior failure instead of a generic setup HTTP 500.

MobileGym preflight opens Scroll Lab in every simulator slot, executes a known
upward swipe, checks that `firstVisibleOrdinal` increases, and releases the slot.
An action returning `ok` without a state change fails preflight. The basic suite
uses `swipe_scroll_list` with observable list-state assertions; the previous
`swipe_navigation` task required an app drawer absent from the simulator used for that run.
The new task ID keeps the changed workload distinct in historical comparisons.

Langfuse score writes retry transient connection errors and HTTP 408/429/5xx
responses up to three attempts using the same deterministic score ID. An
uncertain write can therefore be retried without duplicating scores. Persistent
errors still fail publication and must be resolved before treating remote
reports as complete. Local result artifacts remain the execution evidence.
