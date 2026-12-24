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

- `standby`: no task is active or retained. The board returns it with its own
  words (“待命” / “Ready”). The app creates the standby Live Activity before or
  while entering background so Dynamic Island remains an entry point back to
  the Aico companion app, drawing it in the board's `local_display` words.
- `connecting` / `connected` / `disconnected`: the phone's USB connection
  states. The phone decides when it enters them, because the board cannot
  describe a link it is not on; their words come from the board's
  `local_display`.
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
- `waiting_user`: a finished task [needs the user](human-handoff.md). It
  replaces that task's own `completed` outcome and stays until it is answered
  or dropped, but yields to running work and to newer outcomes. The detail is
  the instruction. The activity has no answer buttons: tapping it opens the
  App, where the user approves or chooses. The stop button dismisses it.
- `completed` / `failed` / `canceled`: the terminal text stays visible in the
  existing Live Activity instead of immediately being replaced with standby.
  A failed task shows a fixed detail (“任务没有完成，详情见 App” / “The task
  didn't finish; see the app”) instead of the error, for the same privacy
  reason as `recovering`.

Completed results are retained for 30 seconds. After expiry, the board sends a
coalesced BLE Wake and returns standby, or the next eligible task. Failed and
canceled outcomes are retained for up to five minutes. These are upper limits:
new activity replaces a retained `completed`, `failed`, or `canceled` outcome
immediately: a new task, or any user turn, typed or spoken in Realtime or
Classic mode. A reply to that turn therefore plays over standby.

App return-entry maintenance fetches the current board snapshot instead of
assuming that no locally tracked chat means standby. Refresh failures preserve
the existing display. Local connection-only updates cannot overwrite a task or
retained result; the native mutation queue enforces this even if JavaScript has
missed a newer board update. A confirmed physical disconnect still shows offline.
Only an authoritative board snapshot can replace task content with standby.

Voice is independent of task progress. `voice_active` adds a small phone badge
to the cat while a voice conversation is starting or running. When replies play
on the phone, native playback state changes the badge to a speaker in both
Realtime and Classic modes. Only `standby` temporarily displays the board's
`local_display.speaking_short` (“播报中” / “Speaking”); task steps, retained outcomes, and connection states keep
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
initial USB ECM connection, foreground companion-app recovery,
completion, and failure. Ordinary tool calls, progress changes, and repeated
snapshots update silently. Alerts are deduplicated by request and transition;
an explicit new USB connection session receives a new connection event ID.

Tasks started in the App, Agent Web UI, or another local Agent entry point use
the same snapshot and local update path.

## Display Stages

`status` remains the task lifecycle field. `display.stage` describes the current
presentation and does not add states to the task manager. The board catalog in
`live_activity_display.go` defines each stage's words:

| Stage | Title (Chinese / English) | Compact word (Chinese / English) |
| --- | --- | --- |
| `thinking` | 思考中 / Thinking | 思考 / Think |
| `acting` | 操作中 / Working | Tool-specific, for example 打开应用 / Open app, 点击 / Tap, 长按 / Hold, 滑动 / Swipe, 输入 / Type |
| `observing` | 查看屏幕 / Checking screen | 看屏幕 / Screen; waiting for the page to settle uses 等页面 / Wait |
| `recovering` | 操作受阻 / Action blocked | 受阻 / Blocked |
| `answering` | 整理结果 / Preparing results | 整理结果 / Summarize |
| `waiting_app` | 打开 Aico App / Open Aico App | 点我跳转 / Open app |
| `waiting_user` | 需要你操作 / Your turn; 请求批准 / Approval needed; 需要你选择 / Choose an option | 待操作 / Your turn; 请求批准 / Approval; 点我选择 / Choose |
| `canceling` | 正在停止任务 / Stopping task | 停止中 / Stopping |
| `completed` | 任务完成 / Task completed | 完成 / Done |
| `failed` | 任务失败 / Task failed | 失败 / Failed |
| `canceled` | 已停止 / Stopped | 已停止 / Stopped |
| `standby` | Aico | 待命 / Ready |
| `connecting` | 正在连接 Aico App / Connecting to Aico App | 连接中 / Linking |
| `connected` | Aico App 已连接 / Aico App connected | 已连接 / Linked |
| `disconnected` | 硬件已断开 / Hardware disconnected | 未连接 / Offline |

Many intermediate steps share a stage. Distinct steps update `short` and
`detail` even when `stage` stays the same; for example, a Device CLI batch moves
through the touch, the wait for the page, and the screen read within `acting`
and `observing`. Short words fit four Chinese characters or ten Latin
characters.

The board owns task semantics and every word the Live Activity shows. The App
and widget lay the words out and never write, translate, or store copy of their
own. The App decides only what the board cannot know: when it is connecting,
connected, or offline, when its own voice session is active or playing, and
that a stop or hang-up tap is pending. The words for all of those come from the
board's `local_display`.

After the manager accepts a cancellation, the task shows `canceling` with
“正在结束当前操作” / “Finishing the current operation” until the executor stops.
Late progress cannot restore an executing stage, and terminal states cannot be
overwritten by late model output.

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

Every snapshot also carries `local_display`, the words for what the phone shows
on its own, in the Agent language:

- `standby`, `connecting`, `connected`, `disconnected`: full displays for the
  states the phone enters while it cannot ask the board.
- `stopping`: the `canceling` display a stop tap shows before the board answers.
- `speaking_short` and `speaking_title` while a reply plays on the phone, and
  `voice_active_title` while the voice session is open with nothing playing.
- `end_voice`, `ending_voice`, `stop_task`: the control button labels.

The App keeps the latest `local_display` for each language as its only copy of
these words. Before it has received any, it shows none of these states; a
reachable board is asked for its snapshot first.

`status` is the task lifecycle:

- `ready`: no active or retained task; the display is standby.
- `running`: the task is executing.
- `needs_app`: the companion app must be in the foreground (`waiting_app`).
- `needs_user`: the task ended and waits for the user (`waiting_user`).
- `completed`, `failed`, `canceled`: the task ended.

`display` is what the phone shows:

- `stage`: one of the [display stages](#display-stages); `standby` only when
  `/api/live-activity/current` has no task to show.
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
{"status":"ok","live_activity":{"request_id":"aico_standby","status":"ready","voice_active":true,"can_stop":false,"display":{"stage":"standby","title":"Aico","short":"Ready","detail":""},"local_display":{"standby":{"stage":"standby","title":"Aico","short":"Ready","detail":""},"connecting":{...},"connected":{...},"disconnected":{...},"stopping":{...},"speaking_title":"Speaking","speaking_short":"Speaking","voice_active_title":"Voice conversation active","end_voice":"End voice","ending_voice":"Ending voice","stop_task":"Stop task"}}}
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
3. Background the app and confirm a standby Live Activity already exists,
   titled `Aico` with the compact word in the Agent language (`待命` or
   `Ready`).
4. Start a task from Agent Web UI and confirm the card changes to `running`
   without reopening the app.
5. Try a task that needs sign-in and confirm the card shows the instruction,
   stops running, and stays until you ask Aico to continue.
6. Confirm completed and failed text remains visible and alerts once; ordinary
   progress and tool updates must not alert.
7. Inspect App and Agent logs for `live_activity` Wake delivery and local board
   sync.
8. Query `/api/live-activity/current` from outside loopback and the USB ECM
   subnet and verify the request is rejected with HTTP `403`.
