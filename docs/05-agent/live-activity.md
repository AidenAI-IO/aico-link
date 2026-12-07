---
sidebar_position: 13
---

# Live Activity / Dynamic Island

Live Activity is Aico's iOS task-status panel and a system entry point back to
the companion app. Task state stays local to the board and phone. Aico does
not register ActivityKit push tokens, publish task state to an Aico-hosted backend,
or use APNs for Live Activity updates.

## Local Update Flow

Foreground and background updates read the same Agent snapshot:

```text
Agent task state changes
        |
        | coalesced BLE Wake (reason=live_activity, no task text)
        v
iOS CoreBluetooth wakes the companion app briefly
        |
        | USB ECM HTTP GET /api/live-activity/current?phone_id=<stable>
        v
Swift native layer parses the latest snapshot
        |
        v
Activity.request / Activity.update
```

The BLE value remains the 12-byte Wake envelope documented in
[BLE Service](../04-services/ble-service.md). It contains only protocol version,
reason, and a monotonic sequence. Task titles, steps, targets, errors, and
results are never carried in the GATT notification. The phone reads those fields
from `192.168.42.1` over the USB ECM link.

The Agent coalesces state-change Wake notifications to at most roughly one every
750 ms. This keeps step updates responsive without sending one BLE notification
per streamed token or character. The iOS side always fetches the newest
snapshot, so skipped intermediate Wake notifications do not lose final state.

## Behavior

The board decides what the Live Activity says. Each snapshot carries a
`display` object with a `stage` and every word the phone shows, in the Agent
language (`zh-CN` or `en-US`). The iOS widget only lays the words out: the
stage picks the icon, the colour, and whether the elapsed timer runs.

- `standby` / `connecting` / `connected` / `disconnected`: the app's own
  connection states. The app creates the standby Live Activity before or while
  entering background so Dynamic Island remains an entry point back to the
  Aico companion app, and fills these displays itself. The board also returns
  `standby` when no task is active or retained.
- `thinking`, `acting`, `observing`, `answering`: the task is running.
  `observing` covers screen capture and the model request that reads the new
  screenshot. Text-only model requests enter `thinking` immediately, rather
  than staying on the previous tool. In both Realtime and Classic modes,
  `answering` displays “整理结果” / “Preparing results”: the backend is preparing
  its result. This stage does not indicate that speech has started playing.
- `recovering`: a tool failed and the task continues. Error text is never
  shown, because private tools can echo the user's data in an error.
- `waiting_app`: an operation needs the foreground companion app. Its compact
  word is `点我跳转` / `Open app`; tapping the activity opens Aico.
- `waiting_user`: after `request_user_action`, the handoff instruction stays
  visible until the user takes over, including after the Agent turn stops.
- `completed` / `failed` / `canceled`: the terminal text stays visible in the
  existing Live Activity instead of immediately being replaced with standby.

Completed results are retained for 30 seconds. After expiry, the board sends a
coalesced BLE Wake and returns standby, or the next eligible task. New work
replaces a retained result immediately. Failed and canceled board snapshots keep
their existing five-minute retention; unresolved handoff does not expire.

App return-entry maintenance fetches the current board snapshot instead of
assuming that no locally tracked chat means standby. Refresh failures preserve
the existing display. Local connection-only updates cannot overwrite a task or
retained result; the native mutation queue enforces this even if JavaScript has
missed a newer board update. A confirmed physical disconnect still shows offline.
Only an authoritative board snapshot can replace task content with standby.

Voice is independent of task progress. `voice_active` adds a small phone badge
to the cat while a voice conversation is starting or running. When replies play
on the phone, native playback state changes the badge to a speaker in both
Realtime and Classic modes. Only `standby` temporarily displays “播报中” /
“Speaking”; task steps, retained outcomes, handoff, and connection states keep
their own text. Playback does not change the task's `stage`, ID, timer, or stop
control. On playback end or interruption, the widget shows the latest underlying
state. The optional `voice_playing` flag belongs to the App's Activity content,
not the board API. Voice start and end send the same coalesced BLE Wake used
for task changes; local playback transitions update ActivityKit without JavaScript.

While standby speech plays, expanded and lock screen presentations can show up
to two lines from the current reply's first 160 characters instead of the generic
speaking description. Realtime uses the assistant's speech transcript; Classic
uses the text passed to TTS. This is a reply preview, not a word-synchronized
caption. The optional `playback_text` message travels on the local voice socket;
the App coalesces text updates and includes `voice_preview` only during playback.
Stopping or interrupting playback removes the visible text. Task details and
retained results always take precedence, even while the speaker badge is visible.
Older endpoints without preview support keep the generic speaking description.

Compact and expanded headers always place the cat, phone badge, and elapsed
timer on the left, and `display.short` on the right. The expanded presentation
uses the system's leading and trailing regions to avoid the camera cutout.
Task title and useful result or takeover instructions appear below. No separate
return-to-app hint or duplicate status heading is shown.

On iOS 17 and later, expanded and lock screen presentations show independent
44 pt icon buttons at the bottom right when their operation is active:

- The phone button uses a `LiveActivityIntent` to POST
  `/api/realtime/voice/stop` without `tasks=1`; the task keeps running.
- The stop button posts the displayed `request_id` to `/api/chat/cancel`;
  the voice conversation keeps running. It never cancels a replacement task
  that has since become current.

Intents run in the containing App process with native USB link checks and
Keychain authentication, without foregrounding the App or relying on JavaScript.
Before network or audio work, the App submits a silent local pending update:
an hourglass on the affected button and `Stopping` for task cancellation. The
task's old action timer is hidden, and repeated taps are disabled. Pending UI
survives older snapshots and is scoped to that control and task ID. It does not
claim completion. Local voice teardown and the board request run in parallel.
After acceptance the App fetches the authoritative combined snapshot; an accepted
background task shows `canceling` until the executor actually terminates. Late
progress cannot revive it. Transport errors release the affected pending control
without declaring success. Native diagnostics record update submission and
acceptance durations separately; iOS controls the actual rendering time. On a locked
phone iOS may require authentication before executing a button.

The app requests a one-time system alert only for high-value transitions:
initial USB ECM connection, human handoff, foreground companion-app recovery,
completion, and failure. Ordinary tool calls, progress changes, and repeated
snapshots update silently. Alerts are deduplicated by request and transition;
an explicit new USB connection session receives a new connection event ID.

Tasks started in the App, Agent Web UI, or another local Agent entry point use
the same snapshot and local update path.

## Target Background Task Display Contract

This section defines the target for the display refactor. The behavior and API
sections elsewhere on this page describe the existing implementation. The new
stages and arbitration rules below still require implementation in the Agent
and App together.

### Purpose and Ownership

The island presents one background task at a time. Its purpose is to reduce
uncertainty by showing what that task is doing now, with as many meaningful,
truthful intermediate steps as the local update path can deliver. The user
should be able to distinguish accepted work, execution, waiting, recovery,
and a confirmed outcome.

Foreground speech uses the independent phone/speaker indicator, with a speaking
label only over standby. It does not replace the task with listening, speaking,
task creation, task query, or result-announcement stages. Ending a foreground reply does not complete a
background task. The indicator and voice hang-up button represent a live
session, including playback and capture pauses. Native state exposes capture
separately; the existing `voice_active` field reports the conversation, not
individual capture cycles. The native session snapshot and lifecycle events
drive local updates even when JavaScript is suspended.

Task-management tools receive the same localized chat labels as other tools,
but their invocation does not itself become the island's main state:

| Operation | Effect on the background task display |
| --- | --- |
| Create | Show the accepted task as queued, or its actual running step if it starts immediately. |
| Query | Preserve the current state; reading a task is not progress. |
| Update | A queued task keeps its queue state with the new title. A running task shows adjustment until the new goal is applied. |
| Cancel | Show stopping after the manager accepts cancellation; show stopped only after the task is terminal. |
| Respond to a user action | Clear the resolved handoff, then show queued or resuming according to the manager's actual state. |

“Delete task” uses cancellation semantics. It must not imply that already
completed actions have been undone. A rejected management request does not
change the task to the requested state. With no accepted task, a foreground
tool failure belongs in the conversation rather than a fabricated task card.

### Stages and Intermediate Steps

`status` remains the lifecycle field. `display.stage` describes the current
presentation; the following vocabulary does not add states to the task manager.
New lifecycle values needed on the Live Activity wire must be mapped explicitly
in both clients rather than inferred from display text.

| Stage | Compact Chinese / English | Enter only when |
| --- | --- | --- |
| `queued` | 排队中 / Queued | Accepted work is waiting for the executor, including a continuation that rejoins the queue. |
| `preparing` | 准备中 / Preparing | The executor has taken the task and is actually preparing its context or resources. |
| `thinking` | 思考中 / Thinking | A text-only model request starts; planning may use 规划中 / Planning. |
| `acting` | Tool-specific | An actual operation starts: 打开应用 / Open app, 点击 / Tap, 输入 / Type, and so on. |
| `observing` | 看屏幕 / Screen | Capturing or analyzing a new screen; settling uses 等页面 / Wait. |
| `recovering` | 重试中 / Retrying | Recovery or a retry actually starts; an unresolved recoverable error uses 受阻 / Blocked. |
| `updating` | 调整中 / Updating | A new goal is accepted for an executing task and is awaiting application. |
| `resuming` | 继续中 / Resuming | Execution actually resumes after handoff or another intentional pause. |
| `answering` | 整理结果 / Summarize | The backend is preparing its result; foreground speech is independent. |
| `waiting_app` | 点我跳转 / Open app | The task is blocked on bringing the companion App to the foreground. |
| `waiting_user` | 等你操作 / Your turn | The task has an unresolved request for the user's action. |
| `canceling` | 停止中 / Stopping | Cancellation has been accepted but the executor has not yet stopped. |
| `completed` | 已完成 / Done | The background task manager confirms completion. |
| `failed` | 未完成 / Failed | The background task manager confirms failure. |
| `canceled` | 已停止 / Stopped | The background task manager confirms cancellation. |

Connection states keep their existing meanings. New artwork may share a pose
with a related stage; missing artwork must not prevent a truthful text update.

Many intermediate steps share a stage. For example, an app operation can show
opening the app, waiting for its page, capturing the screen, reading that
screen, and checking the result. Distinct steps should update `short` and
`detail` even when `stage` stays the same. App readiness waits, browser fallback,
typing, memory, skills, and scheduled-task actions use their actual operation
and progress events, including actions inside a Device CLI shell batch.

Every tool and progress key has a localized label, short word, and safe step
description in the board catalog. Short words fit four Chinese characters or
ten Latin characters. Chat uses the same tool label. Raw commands, arguments,
model reasoning, and private tool outputs are not progress copy. Safe,
user-facing task titles, handoff instructions, and result summaries remain
available under the existing privacy rules.

### Selection and Transitions

The board selects one task and emits one coherent display. There is no timed
rotation between tasks or separate foreground status row.

1. Show the task that currently owns background execution. Its accepted
   cancellation or goal adjustment takes precedence over its older tool step.
2. When execution is idle, retain an unresolved handoff; otherwise select the
   next task in the manager's actual queue order. A resumed task that is still
   queued shows queued, even if its manager lifecycle still says running.
3. When no unfinished work remains, retain the selected task's confirmed
   outcome under the result-retention policy, then show standby.
4. Creating, querying, modifying, or canceling a different queued task does
   not replace the executing task. Another task's terminal event or a foreground
   response ending does not hide execution or its stop button. If execution
   proceeds while another task waits for the user, the waiting task stays in
   task state and becomes eligible again when execution is idle.

Task title, step, timer, and task stop control always refer to the selected
background task ID. A foreground request ID must not replace that identity.
The phone indicator remains independent across every task transition.

Reject late events from an earlier task run, an earlier goal revision, or a
finished tool call. After `updating`, old-goal tool events cannot overwrite the
adjustment; the manager's applied-goal event releases it to the new run's step.
After `canceling`, late progress cannot restore an executing stage. Terminal
states cannot be overwritten by late model output. User-action acknowledgement
must release the old waiting display before continuation begins.

### Update Cadence and Waiting Feedback

Record each real transition immediately, including changes within a tool or
within one stage. Preserve the coalesced local wake cadence of roughly 750 ms.
Within one delivery interval, send the newest valid state; do not replay a
backlog of steps that have already finished. A fast task may legitimately skip
visible stages. Do not delay execution or a newer state to finish an animation
or satisfy a minimum display duration. iOS scheduling can coalesce updates
further, so this cadence is not a guarantee that every step reaches the screen.

The timer measures the current step's elapsed time. Polling, duplicate events,
microphone changes, and copy-only refreshes do not reset it. A real new step
can restart it even when the stage is unchanged. Queued work can show elapsed
queue time; user handoff and terminal states have no running action timer.

When an operation takes time, keep its specific step and elapsed timer visible.
Show external-service waits, reconnection, and retry attempts only from actual
events. A lack of new events is not evidence of a retry, failure, or success.
Do not cycle canned steps, invent completion estimates, or present event-count
increments as a measured percentage. A confirmed disconnect replaces stale
live feedback with the connection state and clears the action timer.

Intermediate transitions update silently. System alerts remain limited to the
existing high-value transitions. New work may replace retained terminal text
immediately; there is no result dwell that blocks its progress display.

### Implementation and Acceptance

The refactor still needs the task manager's queued, goal-updated, goal-applied,
user-action, and continuation observations wired into the display
manager. Today `BackgroundTaskActivity.Observe` handles running, cancelling,
and terminal phases. Selection also needs to use actual execution ownership rather than
the latest request update. App types, native decoding, stage artwork, timers,
and foreground/background sync must consume the same vocabulary. In particular,
both sync paths must retain the same canceled outcome instead of one path
immediately replacing it with standby.

Validate the contract with these behavioral scenarios when implementing it:

- Create B while A executes: A keeps its step and stop target; B appears when
  the executor selects it, without a foreground “creating” interruption.
- Follow a shell batch through touch, page settling, screen capture, and model
  analysis; each real step is eligible for display.
- Update A during a model/tool call: adjustment survives stale events until
  the new goal is applied, and the title and step use the same revision.
- Request cancellation during an uninterruptible call: stopping remains until
  the executor confirms termination; late progress cannot revive A.
- Acknowledge a handoff: show queueing if needed, then continuation and its
  real observation step; do not remain stuck on the old handoff.
- Complete a foreground reply or toggle the microphone while A runs: A's
  stage, timer, identity, and task control remain intact.
- Compare native background sync and foreground polling for queued, handoff,
  terminal, disconnect, and reconnect states; they select the same display.

## Privacy and Availability Boundaries

- No ActivityKit push token or push-to-start token is requested or registered.
- The Agent contains no relay, registration, or direct APNs publisher path.
- BLE carries no task content. The content-bearing request stays on the USB ECM
  subnet and is restricted to the phone connected to the board.
- Live Activity does not grant continuous iOS background execution. BLE Wake
  opens only a short CoreBluetooth-triggered execution opportunity.
- A reliable background refresh requires an active BLE Wake subscription and a
  working USB ECM path to `192.168.42.1:8080`.
- The app should create a standby Live Activity before suspension. If the user
  force-quits the app, removes Bluetooth permission, disconnects USB, or iOS
  declines background execution, updates wait until the app is opened again.
- There is intentionally no APNs fallback and no remote push-to-start path.

## State Model

When an async chat request provides a `request_id`, the Agent maintains a
`live_activity` snapshot for that request:

```json
{
  "request_id": "chat_...",
  "locale": "en-US",
  "status": "running",
  "task_title": "Send the report",
  "display": {
    "stage": "observing",
    "title": "Checking screen",
    "short": "Screen",
    "detail": "Reading the screen after the action",
    "tool_label": "Touch",
    "timer_started_at": "2026-06-12T07:00:01Z"
  },
  "progress": 0.21,
  "shows_progress": true,
  "can_stop": true,
  "voice_active": true,
  "started_at": "2026-06-12T07:00:00Z",
  "updated_at": "2026-06-12T07:00:02Z"
}
```

`voice_active` reports the independent voice conversation, even after the task
finishes. `can_stop` only controls the displayed task's stop button.

`status` is the task lifecycle:

- `ready`: no active or retained task; the display is standby.
- `running`: the task is executing.
- `needs_app`: the user must act on the phone (`waiting_app` or
  `waiting_user`).
- `completed`, `failed`, `canceled`: the task ended.

`display` is what the phone shows:

- `stage`: `thinking`, `acting`, `observing`, `recovering`, `answering`,
  `waiting_app`, `waiting_user`, `canceling`, `completed`, `failed`, or `canceled`;
  `standby` when `/api/live-activity/current` has no task to show.
- `title`: the full state name for accessibility and system alerts.
- `short`: the compact Dynamic Island word, up to four Chinese characters or
  ten Latin characters, including the return prompt `点我跳转`.
- `detail`: the current step.
- `tool_label`: the name of the tool the step uses, if any. A tool outside the
  board's catalog reads as a generic "Use tool", never as its identifier.
- `timer_started_at`: starts the elapsed timer; absent shows no timer.

Each tool's label, compact word, and steps live in one board catalog
(`live_activity_display.go`). A tool reports progress inside a call by a key
that the catalog translates, so no step reaches the phone untranslated. Chat
`tool_call` and `tool_result` messages carry the same `tool_label`.

A successful app launch moves to `observing`. Screen capture and the next
model request that analyzes that screenshot also use `observing`; retaining
an older screenshot in context does not make a later text-only request a
screen-reading turn. Raw model reasoning is never shown.

The widget uses the same layered black cat in all stages, changing its eyes,
paws, tail, and small props. Assets and poses live in the App extension, not
in board payloads. Only stage changes animate, with a 1.2-second SwiftUI data
transition. Reduced Motion and Always-On use the static final pose; iOS 16
uses system transition timing. See [Apple's animation guidance](https://developer.apple.com/documentation/widgetkit/animating-data-updates-in-widgets-and-live-activities).

Device CLI updates the current task as each device action executes inside the
shell, including the wait for the screen to settle and the final screen read.
A batch can advance through several actions within one BLE update interval.
CLI progress omits raw commands, tool output, and private arguments.

`phone_app_state` events additionally report `return_entry` and
`return_entry_available`. When the iOS app is backgrounded or inactive, it can
report `return_entry="dynamic_island"` so board-side recovery logic knows that a
visible companion-app entry may return the user to the App.

## API

### Query One Request

```http
GET /api/live-activity/status?request_id=<id>
```

Response:

```json
{
  "status": "ok",
  "live_activity": {
    "request_id": "chat_...",
    "status": "running",
    "task_title": "Open Settings",
    "display": {"stage": "observing", "title": "Checking screen", "short": "Screen", "detail": "Checking the screen", "tool_label": "Look at screen"},
    "progress": 0.21,
    "shows_progress": true,
    "can_stop": true
  }
}
```

### Query the Current Task

The native BLE Wake handler uses:

```http
GET /api/live-activity/current?phone_id=<stable-phone-id>
```

When no matching active or retained task exists, the endpoint returns standby
with the independent voice indicator:

```json
{"status":"ok","live_activity":{"request_id":"aico_standby","status":"ready","voice_active":true,"can_stop":false,"display":{"stage":"standby","title":"Aico","short":"Ready","detail":""}}}
```

`GET /api/chat/result?request_id=<id>&offset=<n>` also includes a
`live_activity` field so foreground chat polling can update ActivityKit through
the same local native module.

## Configuration

The only required Agent setting is that Live Activity snapshots remain enabled:

```toml
[advanced_settings.runtime.live_activity]
enabled = true
```

`enabled` is the complete Live Activity configuration surface. The Agent has no
backend URL, APNs credential, registration-token, or board-ID setting.

The iOS app may optionally set `LIVE_ACTIVITY_PHONE_ID`. When empty, the native
layer persists `identifierForVendor` as the stable phone ID used to filter the
board snapshot.

## Apple Developer Prerequisites

- Enable Live Activities for the app and include the
  `AidenLiveActivityExtension` Widget Extension.
- Push Notifications capability and APNs credentials are not required for this
  local-only flow.
- Enable the Bluetooth background mode required by the existing BLE Wake
  service and test on a real iPhone; the simulator cannot validate USB ECM or
  CoreBluetooth background delivery.

## Verification

1. Pair the iPhone with the board and confirm `wake_subscriber=true` from
   `/api/bluetooth/status`.
2. Connect the phone over USB and confirm it can reach
   `http://192.168.42.1:8080/api/live-activity/current`.
3. Background the app and confirm an `Aiden Ready` Live Activity already
   exists.
4. Start a task from Agent Web UI and confirm the card changes to `running`
   without reopening the app.
5. Trigger `request_user_action` and confirm the card alerts once, displays
   the suggested action, and remains in the handoff state after the Agent turn
   stops.
6. Confirm completed and failed text remains visible and alerts once; ordinary
   progress and tool updates must not alert.
7. Inspect App and Agent logs for `live_activity` Wake delivery and local board
   sync.
8. Query `/api/live-activity/current` from outside loopback and the USB ECM
   subnet and verify the request is rejected with HTTP `403`.
