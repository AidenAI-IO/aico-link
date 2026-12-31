# Foreground and Background Agents

The [User Agent](user-agent.md) owns the displayed conversation across Classic
and Realtime. Classic executes ordinary requests directly using the runtime
tools and delegates only work that should continue independently of the turn.
Realtime also delegates ordinary device work to the daemon-owned
task manager. The manager and delivery queue persist across mode changes.

Realtime voice mode uses two cooperating agents:

- The realtime voice model is the foreground agent. It owns the live
  conversation and must not wait for device operations or long-running work.
- The legacy agent loop is the background agent. It executes queued tasks with
  the existing runtime tools, memory, and episode recording.

The orchestration layer lives in `internal/agenttask`. It owns task data,
state transitions, queueing, cancellation, and terminal notifications without
depending on `internal/agent`. The daemon supplies a narrow runner adapter that
maps `Run(ctx, prompt)` to the legacy `agent.Runtime`.

The two conversation contexts are persisted separately under the configured
session root: `sessions/user` contains the realtime foreground conversation,
while `sessions/workers/<task_id>` contains each Worker device-operation context.
The user context retains foreground tool calls and results on disk. The realtime
model gets a text snapshot, not a copy of this log or the Worker's tool trace.

At each connection, including provider rotation, the daemon reads the last
10 user turns from `sessions/user`. It selects user and assistant text newest
first, within an estimated 1,800-token budget, then restores chronological
order. If the last non-system message is more than 30 minutes old, or there
is no timestamp, the conversation becomes an `<earlier_conversation>` reference
instead of live turns. Dates use the phone's time zone when available. The
model must not resume old work or announce previous results unprompted.

A separate 1,024-token estimate covers work. The daemon prioritizes active,
queued, and cancelling tasks under their latest goals, even with no transcript.
It then includes recent outcomes from saved notices and successful task queries,
once per task. A creation receipt can refresh a task's status, but cannot reveal
a pending or suppressed result. If a task is gone and no outcome was recorded,
its outcome is unknown. This snapshot never acknowledges the delivery queue.

The provider receives the opening time and current device information separately
from saved history. The snapshot includes the elapsed time since the previous
conversation when known. Volatile information never changes the stored system
prompt. Snapshot construction requires no extra model call, and its budgets do
not limit the current live session. See [Realtime voice](realtime-voice.md#event-and-history-lifecycle)
for the provider-specific transports.

The backend also exposes [schedules and routines](./schedules-and-routines.md)
through the `schedule` tool. MCU timer expiry resumes scheduled work in its
originating backend conversation, following compaction revisions. A background
Worker can manage schedules with `schedule` without taking the device lock.
The stored `kind` selects background or GUI execution when the task is due.

The foreground realtime session can be activated by either the physical GPIO
wakeup signal or a text request to `/api/chat`. A text request submitted while
no realtime session is connected stays queued while the daemon connects, then
becomes the first user message in that session. GPIO initialization failure does
not disable `/api/chat` activation, which keeps the same foreground path usable
on PC and other hosts without board GPIO.

An outstanding foreground response has a 60-second no-progress timeout.
Accepted assistant text/audio and foreground tool calls/results renew that
deadline; microphone traffic, input transcript refinements, usage reports, and
stale response events do not. Each helper routing decision has a separate
10-second timeout. An idle conversation with no pending turn is not timed out.
Timeouts fail the pending text request and close the realtime session, including
its playback and foreground tool context. Explicit cancellation uses the
provider's ResponseInterrupter when available, stops playback and foreground
tools, and retains admission ownership until the terminal acknowledgement.
Late output cannot renew the cancellation deadline. Unsupported interruption,
a failed write, or a missing acknowledgement closes the session; the next
request then reconnects and restores history. Successful cancellation keeps
supported provider sessions connected. Background tasks have their own
lifecycle and are not canceled by canceling a foreground response.

Gemini interrupts through clientContent with turnComplete=false, leaving the
server waiting for input rather than requesting another answer. This follows
Google's ClientContent interruption semantics without switching off automatic
VAD (manual activityStart requires that switch). Gemini's interrupted followed
by turnComplete is normalized to a canceled terminal response; the daemon
retains the interrupted response's terminal ownership even when it has no ID,
without consuming the new user's pending input. See the [official protocol](https://github.com/googleapis/googleapis/blob/64aa30b277168edd20efee0c9ceb4ca01248931d/google/ai/generativelanguage/v1beta/generative_service.proto#L1589).
The empty-content cancel payload is covered by a local WebSocket protocol test;
its behavior against the deployed Gemini service still requires live validation.
Gemini tool-call cancellation is scoped to the listed call IDs: it cancels those
foreground invocations and drops their late results while preserving other
parallel calls and the response lifecycle.

Chat admission logs include the incoming and active request IDs, response ID,
occupancy duration, and each admission guard. Response completion, cancellation,
timeout, and session release are logged separately for diagnosing busy reports.

## Foreground tools

[All realtime providers](realtime-voice.md) use client delegation. GPT-Live
(including `openai/gpt-live-*` on OpenRouter), Qwen Live and Moss Live emit
native events and receive no tools. Gemini, xAI, Volcengine, Speko, StepFun
and OpenRouter GA models receive only `delegate(objective, context?)`. The daemon
routes both forms in order. Local rules can start an independent GUI task.
The helper model handles other requests—choosing the Worker kind and target
for new work, corrections and explicit cancellations—and can supply a single
operation for a new GUI task, including a tap on a visible target.
The voice model never calls a task-management tool. Realtime appends new
GUI goals to the current editable GUI task. The latest delegation receives
progress and the combined result. The router logs this as `actions=update`
with `reason=gui_append`. Classic keeps its separate task queue.

Only Classic exposes these task tools:

| Tool                    | Purpose                                                                          |
| ----------------------- | -------------------------------------------------------------------------------- |
| `create_agent_task`     | Queue `gui` or `background` work and return immediately with a task ID.          |
| `cancel_agent_task`     | Cancel queued work or request cancellation of running work.                      |
| `update_agent_task`     | Replace the complete goal of queued or running work.                              |
| `query_agent_task`      | Read task state, results, and a progress summary. Omit the ID to query all outstanding tasks. |

`create_agent_task` only enqueues work. Once the requested work is queued and
only waiting remains, the foreground acknowledges it once and ends its reply.
If it already acknowledged the request while the tool ran, it stops there.
Neither the submitted goal nor the `tasks` snapshot proves success. The
foreground reports success only when a later automatic update or
`query_agent_task` result for the same task ID shows `completed` and confirms
the requested outcome. It queries current state only to answer a progress
question or choose its next action. A failed or cancelled outcome is
reported as such, together with any steps the result lists as already
completed. The tool description and default instructions both state this. Work
the foreground completes with its own tools, such as saving a memory, is
reported directly.

When the user changes work that is already outstanding, the foreground calls
`update_agent_task` with the task ID and the complete replacement goal. It does
not cancel the old task and create a new one. An unrelated new request is not a
change: it gets its own task through `create_agent_task`, even while other work
is running, because folding it into running work interrupts that work. Queued
work reads the replacement goal when it starts. Running work receives the
replacement as an in-context steer: the current model or tool call is
interrupted, the updated goal is added to that worker's own conversation as a
user message, and the agent loop resumes with the same task ID, keeping what
the run has already done.

`create_agent_task` always starts new work; the code does not check for
duplicates. The foreground decides from its conversation whether a request
repeats work that is still under way, and then says the work is in progress or
checks it with `query_agent_task` instead of creating it again. Without a task
ID, `query_agent_task` returns the tasks still in flight plus the finished
tasks whose result has not been delivered to the foreground yet. A request to
retry work that already finished or failed creates new work. A misjudged
repeat runs the work twice; a new request is never held back or dropped.

In Classic, `create_agent_task`, `update_agent_task`, and
`cancel_agent_task` keep their top-level response fields. When the task
executor has a manager, it includes a `tasks` array even if it rejects the
operation. The array lists the same outstanding work as `query_agent_task`
without `task_id`, or `[]` when none remains. For invalid IDs, query, cancel
and update return only IDs, statuses and short prompts; update also excludes
tasks that cannot accept a new goal. These snapshots do not request progress
summaries or trigger another model call.

An error without `tasks` does not mean the list is empty. The task manager
may be unavailable.

In Classic, `query_agent_task` summarizes only tasks selected by
that call. With `task_id`, it considers only the specified task. Without
`task_id`, it considers the outstanding tasks returned by the query. A live
Worker's latest progress report supplies `summary` directly. For selected tasks
without a report but with a retained Worker model request, it creates a fork. Each
fork uses the helper model with the Worker's conversation and tool definitions.
When both models are the same, the provider can reuse the shared request
prefix for KV caching. A different helper receives the visible transcript
without provider-specific continuation IDs or reasoning. The fork appends a user message asking for
progress and makes a single model attempt.
The result appears as `summary` or `summary_error` on that task. The fork never
executes tools or writes to the Worker conversation. An empty list requires zero
model requests. Tasks without a retained request, such as tasks that are still
queued, return their structured status and result fields.

Classic and the Workers share the memory plane. Realtime delegates memory
and history requests rather than calling memory tools directly.

## Ending a conversation

All realtime providers use client delegation alone for spoken
session control. The routing model distinguishes a request to end this
conversation from stopping a task or hanging up a call on the phone. Its
`end_conversation` decision starts no Worker and sends no commentary. The
daemon lets an active response finish and drains any queued audio. If Live
does not reply, it can return to standby without waiting for a new response.
Neither participant's words are matched against a list of exit phrases.

On function-based providers, the `delegate` response reports `ending`. This does not introduce a
new state: `runRealtimeSession` returns, and the outer loop waits for the next
GPIO wakeup or `/api/chat` activation, exactly as it does after any other
session ends.

Teardown is deferred rather than immediate, because cancelling the session as
soon as the tool returns would cut off the farewell mid-sentence:

1. The tool result only records the request; the session loop owns teardown.
2. On `response.done` for the farewell, playback is finalized and a drain
   starts, bounded by a 30 s timeout.
3. Standby begins once the drain reports the speaker is empty.

The request is abandoned if the user re-engages first, via either
`input_audio_buffer.speech_started` or a text request through the chat bridge.
Both keep the session open and answer the new input instead. A text request that
arrives while the farewell response is still active is queued until its
`response.done`; during playback drain it starts immediately. The daemon does
not request a new response for an update during the goodbye. Live commentary
does not request a response and is still forwarded.

Background work continues during standby. The [User Agent](user-agent.md)
tries to deliver results by app notification. If that
fails, they wait for the next session instead of waking the device for speech.

## Task lifecycle

Tasks use the following states:

```text
created -> queued -> running -> completed
                            -> failed
                            -> cancelling -> cancelled
                 -> cancelled
```

Producers submit an `agenttask.Request` with a kind, system prompt, description, and tools. They can also supply private input material and model budgets. Tools can carry an executable implementation bound to a working copy, or name a registered runtime tool. Realtime assigns local phone commands to GUI Workers and lets the helper model select the kind for other requests. In Classic the foreground chooses the kind through the optional `kind` argument of `create_agent_task`. Use `gui` (the default) for phone or connected-device actions and `background` for device-free lookups, calculations, standalone Aico speaker volume requests, or work that needs only calendar, contacts, location or health data connected in the Aico App. Neither can request `recap`.

A GUI task created by the foreground carries no tool list or system prompt: its worker builds the GUI definition from the connected device, the current configuration, and the tool catalog each time it runs. Background work delegated by the foreground is queued with its complete definition: the background system prompt, the permitted tools registered at that time, and the current local time as task material. Tools are queued by name and resolved when the work runs. The background definition allows lookup and read-only recall tools (`aico_status`, `web_search`, `web_scraper`, `weather`, `wikipedia`, `recall_memory`, `recall_session_chunks`, `skill_list`, `skill_read`) plus `schedule` and `audio_volume`. The latter reads or changes Aico's own playback volume through `audio_service` without waiting for the GUI device lock. Phone, app and call volume still require GUI work.

Background work also handles phone data that the Aico App serves without the screen: `bridge_calendar` (query, create, delete), `bridge_contacts` (query, create), `bridge_location` and `bridge_health`. Like the shell below, these tools are bound to the task, so they neither take the Worker lane nor attach the USB keyboard. Unlike the registered tools, they never tap the Dynamic Island to bring the App forward; if the App cannot answer in the background, the result reports why and what was already created or deleted. The foreground is told to hand only the unfinished part to GUI work, so completed creates are not repeated. When the goal changes, the Worker is instructed to check the calendar or contacts before creating an item that an earlier run may have added. Updating a contact still requires GUI work because BLE Wake cannot do it. In Realtime, the helper model is told to use background work for the apps listed in `app_connected_apps`, and only while the App can answer in the background. Until the App sends its first environment report, that list is unknown and all four kinds of data count as connected. After that, an app the user has not connected, or an unreachable App, leaves the request as GUI work, which can use the screen.

Both GUI and background tasks delegated by the foreground can call `aico_status` with `{}` to check the Aico Link controller's hardware resources without operating the connected device.

Call `audio_volume` with `{}` to read, `{"volume":40}` to set an absolute level, or `{"delta":-10}` to lower it by ten points. Relative changes are limited to the 0–100 range. The shared tool keeps each adjustment and readback together so concurrent workers do not calculate changes from the same stale level.

A background worker delegated by the foreground also gets its own `shell`, bound to the task rather than named: a copy of the registered shell that runs one-shot commands only, exports no screenshot, and sets `AICO_DEVICE_CLI_DISABLED`, so by default `device-cli` refuses to run before it sends any request. The variable is a default safeguard, not a security boundary: a command that unsets it, or calls the Agent's HTTP tool API directly, can still reach devices, because every component runs as root and the board trusts loopback requests. Its description offers precise time, calculations, file reads and HTTP requests and says it cannot reach any device. Because a bound tool is not a registered device tool, the shell does not take the Worker lane either. Its system prompt tells the worker that its final reply is the result and ends the work, so missing information or needed device work is reported in the result for the foreground to follow up.

HTTP task responses expose tool names for the Web UI. Classic task tools return only the task id, goal, status, outcome, timestamps and progress summaries; the kind, tools, system prompt and input material stay private to execution. Each worker run logs its task id, kind, conversation and tool count.

The manager schedules by `kind`. GUI work uses an isolated device session with state hooks (initial screenshot, device state, and turn memory recall). Background and recap work use a fresh in-memory conversation. All three run the same multi-turn `AgentLoop`. A task that names tools exposes only those. A GUI task that names none, such as one created by the foreground, exposes the current tool catalog; a background or recap task that names none runs without tools. Tasks that borrow device-bound registered tools wait for the shared device runtime and remain preemptible; concurrent-safe registered tools (such as memory, skill, or web lookups) run without holding the device lock. All recap tasks share a single execution slot.

Internal producers can submit `background` work with `Silent=true`. [Proactive Feed](proactive-feed.md) supplies its own prompt, snapshot and tools. These tasks have no shell, volume controls or device tools. They stay out of task lists, Live Activities and foreground completion reports.

During idle maintenance the memory module reads its fixed sources, snapshots new material, and binds its tools before submitting a recap. An empty batch skips model execution. Active realtime voice sessions and foreground runs pause idle memory maintenance via `MemoryTaskStarted` / `MemoryTaskFinished`. If a recap is already outstanding or the queue is full, the material stays pending and resumes once the occupying recap finishes. History-clear consolidation and explicit notification drains can queue their own recap. Each producer waits for its own task ID, checks completion, validates the staged changes, then writes the documents or facts and advances its cursor. A recap is complete when its final answer is `DONE` on its own (case, Markdown emphasis and closing punctuation are ignored); any other answer, such as a question or a refusal, commits nothing. When a completed run had an edit rejected, an edit whose arguments could not be read, or a call the loop did not run, its accepted edits are committed, but the batch's saved records are kept and marked integrated instead of deleted, since a rejected entry may not have reached the documents. A run that ends unconfirmed, exhausts its step budget, truncates its output, keeps returning neither a tool call nor an answer, runs out of its own time, or has its staged edits rejected counts as a failure of that exact material. A recap gets eight seconds per step. The loop runs one tool call per turn; when a response asks for more, the model is told the others did not run. Material that joins later starts a new count. After three consecutive failures of the same material, document consolidation drops those messages and marks the batch's records as merged without deleting them, and notification memory advances its cursor past that batch without saving memory. Records the user asked to forget are deleted once the documents are committed, even if the run's deadline expires. Each forget is recorded in the document state before the documents are published, with the lines it deleted, and cleared once its records are deleted and the ledger redacted. A removal or redaction that fails is retried at the start of each later run until the record is gone or has been edited since. A forget whose deleted lines are still in the documents belongs to a run that never published: it is dropped without deleting anything, and its request, still queued, is consolidated again. While one is pending, the memory worker schedules a retry every five minutes, including after a restart, so it does not wait for new material, and the record is kept out of consolidation. A forget names the record's revision and creation time, so a record saved later under the same id is not removed. Provider outages, cancellation, and queue contention are not counted. A fact review that fails settles without annotations until the facts or `now.md` change. Before publishing memory documents, recap checks the revisions of the source records it read. If one was changed or forgotten, it discards the staged edits and retries from current records. Material arriving after the snapshot is processed on a later pass. Cancelling a producer waiting for a recap cancels its task. Memory recaps run silently and are excluded from foreground `Outstanding()`, Web UI task lists, reorder lists, and `CancelAll()`. Saved notification facts can also annotate an existing matching entry in `now.md` through a task exposing only `annotate_now`. Changes to existing matters or saved facts trigger another review. The worker validates the source facts before publishing an annotation.

Queued cancellation is immediate. Running cancellation first publishes
`cancelling`; it becomes `cancelled` after the legacy runtime returns from
context cancellation. Cancellation cannot undo side effects, so a cancelled run
reports the tool calls that had already succeeded as its result (tool, input,
and output, most recent 20). The foreground receives this with the `cancelled`
status and can tell the user what already happened.

Task updates follow these state rules:

- `created` or `queued`: replace the stored goal before execution.
- `running`: replace the stored goal and publish a latest-wins steer to the
  active worker.
- `cancelling` or terminal: reject the update.

Every goal has a revision. Persisting a steer in the worker's conversation
advances the applied revision. If the run returns after an update but before
persisting it, the manager discards that stale result and immediately runs the
latest complete goal again. This closes the race between a direct final answer
and an update arriving after the agent loop's last steer check.

Recap and background tasks run in an in-memory conversation that holds only
the task's system prompt, its tools and this run's user message, and they do
not take the Worker lane. Images returned by `read_image` stay in memory for
the next model call. If the worker saves its transcript for user takeover,
it saves those images alongside the transcript. A GUI task runs in a Worker execution session: a
child Runtime with its own conversation under `sessions/workers/<task_id>/`,
serialized with other device work on the Worker lane. Neither touches the user
conversation. A task that carries its own system prompt and tools runs with
them; a foreground GUI task carries neither, and its worker builds both from
the current configuration and tool catalog each time it runs.
The GUI system prompt depends only on configuration, skills, and tools,
so GUI tasks share a cacheable prefix; the user profile current when a GUI
conversation starts arrives in its first state message instead.
An update keeps the same Worker session. A new task starts fresh, so the foreground writes
each task as a self-contained description, preserving the user's intent,
constraints, scope, and relevant known information without inventing missing
information. The recap worker uses the task’s system prompt and tools against
the bound batch.

Worker conversations are not archived into the user conversation's chunks, so
`recall_session_chunks` from the user agent or another task does not find a
finished GUI task's turns. Recalled text is historical evidence, not a new
instruction or verification of current state.

An opt-in evaluation checks this with the configured real model, synthetic
historical values, and a stubbed device shell. It compares recall with and
without task archives, including corrected goals and intervening tasks, and
checks that a user-saved screen value is still found through `recall_memory`.
Tool turns are bounded, followed by one reply without tools, and each result
records whether a miss came from the wrong store, an empty recall, an unused
result, or the exhausted budget. Run it
inside the pinned test image with `AICO_TASK_MEMORY_LIVE_CONFIG` pointing to a
private `agent.toml`, `AICO_TASK_MEMORY_LIVE_REPEATS=3`, and optionally
`AICO_TASK_MEMORY_LIVE_RESULTS` pointing outside the checkout to save the
responses and usage:

```bash
bash scripts/build-agent-webui.sh --native
cd src/agent
go test -v -count=1 -timeout=12m ./internal/agent -run '^TestTaskConversationMemoryLive$'
```

## Queue order and the Web UI

The scheduler starts the earliest queued task whose kind can run alongside
work that already holds a slot. A `gui` task blocks other `gui` tasks until
its runner exits. A `recap` task blocks other `recap` tasks.
`background` blocks nothing. Tasks of the same kind still start in queue order.
The queue holds at most 64 waiting tasks;
`create_agent_task` reports a full queue as an error. Finished tasks are pruned
after delivery once they pass the retention window so the process-lifetime
manager does not grow unboundedly.

The Web UI inspector lists unfinished background tasks and can cancel,
reorder, and inspect them through these endpoints:

| Method and path | Purpose |
| --- | --- |
| `GET /api/agent-tasks` | `{"enabled": bool, "tasks": [...]}`: unfinished tasks, started work first, then waiting work in run order. `enabled` indicates whether the server has a task controller. `takeovers` lists finished tasks [waiting for the user](human-handoff.md#how-it-works). |
| `GET /api/agent-tasks/{id}` | `{"task": ..., "timeline": {"steps": [...], "omitted": n}}` for one task. |
| `DELETE /api/agent-tasks/{id}` | Cancels the task, with the same rules as `cancel_agent_task`. |
| `GET /api/agent-tasks/history` | Finished tasks, newest first, 20 per page. Pass `next_cursor` as `before` for the next page. |
| `GET /api/agent-tasks/history/{id}` | One finished task with its result and steps. |
| `POST /api/agent-tasks/history/{id}/resume` | Continues a stopped, failed or interrupted background task when `can_resume` is true. Returns the queued attempt ID; history groups attempts under the original ID. A missing checkpoint or an unresolved tool call prevents continuation (`409`). |
| `DELETE /api/agent-tasks/history/{id}` | Removes a finished task from history and answers `204`. Execution records remain on disk until normal retention removes them, protecting memory evidence. |
| `PUT /api/agent-tasks/order` | `{"task_ids": [...]}` sets the order of queued tasks. The list must name exactly the tasks queued now; otherwise the request answers `409` and nothing changes. |
| `POST /api/agent-tasks/{id}/takeover` | `{"option_id": "..."}` answers a finished task that waits for the user and, unless declined, queues the follow-up task. |

The timeline is an observer view, not the backend context. It keeps the 40 most
recent steps per task: status changes, Worker progress, tool calls (updated in
place by their result), and assistant messages. Progress text has the same
2,000-character limit as the live report. Output of
tools that read private phone data (clipboard, calendar, contacts,
notifications, location, health) is left out. Timelines are kept in memory for unfinished tasks
and the 16 most recently finished ones, and are lost when the daemon restarts.

Task history shows completed runs of user-visible GUI and Background tasks. Open a task to see its goal and outcome, with progress messages in order alongside tool steps, even after an Agent restart.

For Recap and silent Feed diagnostics, the Agent keeps the latest 100 executions in total in `/userdata/agent/log/recap/`, one JSONL file per execution. To inspect a known task on the board, substitute its full ID below.

```sh
task_id=task_REPLACE_ME
cat /userdata/agent/log/recap/*-"$task_id"-*.jsonl
```

Each trace records when the worker started, its purpose, tool names and outcomes, and its final status. `confirmed` means the model returned the required `DONE` acknowledgement. The trace ends at worker completion. The producer then validates the staged edits and commits them only if validation succeeds. The commit result is outside the trace. If the terminal entry is missing, the last event shows the last step successfully written to disk. The worker can continue after a trace write fails. The trace omits memory material, tool arguments, raw results, and model replies.

## Backend interruption context

Backend execution writes persisted `notice` messages when a run stops early,
so the next model request can distinguish interrupted work from completed work.
These notices belong to `sessions/backend`; frontend playback and task-result
delivery retain their own lifecycle.

| Situation | Notice and behavior |
| --- | --- |
| Cancel a running task, cancel a legacy chat request, STT wakeup cancellation, or service shutdown | `Interrupt [canceled]`; completion is not confirmed. |
| Another `Runtime.Run` takes over | `Interrupt [preempted]`. Creating a queued backend task does not preempt its predecessor. |
| Execution deadline expires | `Interrupt [deadline_exceeded]`. |
| Submit chat steer | `Interrupt [steer]` immediately before the replacement user instruction; the same run continues. |
| Update a running task | `Interrupt [steer]` immediately before the replacement goal in the worker's conversation; the same run continues. |
| A model/tool call was interrupted but its steer was withdrawn or yielded no text | `Interrupt [steer_resumed]`; continue the original task from its last confirmed state. |
| Unrecovered model request failure | `Interrupt [model_error]`. |
| Model reached its output token limit, usually while reasoning, before a reply or tool call | `Interrupt [output_truncated]`. The empty model turn is not stored, so the next request can resume the conversation. |
| Context budget, compaction, or other execution failure | `Interrupt [execution_error]`. A model turn with no reply and no tool call is not stored in history. |
| Iteration or time budget exhausted, or repeated parsing failures | `Interrupt` with the stop reason. |
| Device CLI reaches the unchanged screen limit or loses HID input | `Interrupt [device_no_effect]` or `Interrupt [hid_disconnected]`. |
| Other repeated actions or stalled tool results | The loop guard adds a notice and the run continues. |
| Incompatible device touch mode | `Interrupt [device_mode_mismatch]`. |
| Runtime panic | `Interrupt [panic]`, when persistence remains possible; the panic is rethrown. |
| Abrupt process exit with no recorded end | `Interrupt [agent_restart]`, recovered before the next backend input; completion is unknown. |
| Successful `wait_for_wakeup` | `Pause [...]`; intentional suspension is not task completion. |

The runtime atomically records `.pending-run.json` in `sessions/backend` before
execution. It clears the record after a normal end or after persisting an
interruption. A failed notice write leaves a recovery record; if recovery also
fails, the next run reports the error instead of executing without that context.
Recovery follows active compaction lineage, deduplicates notices, and preserves
history rotation/clearing.

Notices are appended after tool results, preserving tool-call/result pairing.
They tell the model to verify the current device state before repeating an action,
because cancellation cannot undo side effects. Tools that ignore cancellation
must return before the loop can record their result and finish.

Normal answers, recovered model errors, individual recoverable tool errors,
HTTP client disconnection, foreground realtime interruption, and stopping TTS
after the loop completed do not produce backend interruption notices. Canceling
queued work does not interrupt an active AgentLoop;
the task manager handles those state changes separately.

## Result delivery

```mermaid
flowchart TD
    T["Task manager: final result"] -->|"Publish event"| Q["Persistent EventQueue"]
    Q -->|"Live: one event per push"| L["Commentary"]
    L -->|"Write succeeded"| Q
    Q -->|"Other providers"| D["Realtime delivery: batch, prioritize, retry"]
    D -->|"Send when the active session is idle"| S["Realtime session"]
    S -->|"Text saved or voice playback drained"| D
    D -->|"Ack delivered result"| Q
```

The task manager publishes `task.finished` to a persistent event queue. The
realtime daemon subscribes to changes and reads pending events without
claiming them once a user has activated the session. For Live sessions with
commentary, each event is pushed and acknowledged on a successful write.
Playback and interruption handling are up to the server.

For other providers, the daemon batches normal-priority
outcomes in a 500 ms sliding window and injects them as a user message once the
foreground is idle. Live speech, active model responses and bridged chat requests
take precedence.

Text delivery is acknowledged after the reply is saved to the conversation
history. Voice delivery waits for playback to drain. Unacknowledged events
remain pending across provider and process restarts. The queue retains the last
100 settled IDs for publish deduplication. The daemon attaches the queue to the runtime's process-lifetime task manager,
which memory maintenance also uses for its recaps. Clearing history or a
handoff reset suspends that manager instead of closing it, which stops all
work, silent recaps included. Suspend returns once every
runner has returned, so nothing runs while the queue is released, its file
reset and reopened. Visible outcomes are recorded first; one whose write is
still failing settles in memory and is never written into the reopened queue.
Tasks submitted meanwhile start once the queue is attached again. A cancelled
recap is not a failure: the messages a history clear removes were already
saved as memory material, and are consolidated afterwards. A failure while recording
an acknowledgement can cause a repeat after restarting the process. The
foreground can also settle an interrupted voice result if the user does not
want to hear the rest. See [Event and history lifecycle](realtime-voice.md#event-and-history-lifecycle).

Calling `cancel_agent_task` for a terminal task preserves its historical status.
The daemon rechecks the queue before injection and skips a suppressed result.
A response already sent to the provider can finish normally.

## Worker progress and final answers

GUI and background Workers can include a short, optional
`<progress>Found the order. Checking its shipping status.</progress>` alongside
a tool call. Workers are prompted to report the first confirmed milestone,
especially before a slow operation. If no update has arrived after two tool
turns or a turn lasting at least ten seconds, the Worker gets one reminder
on its next model turn. No separate model call runs while a tool is busy.
A progress-only turn continues the loop. The Worker keeps the tagged text
alongside the tool call in its own history, so findings remain available
when older screenshots are pruned. Only visible model text is parsed, never
reasoning or tool arguments. The latest milestone is available
as `progress` in the running task and in its timeline. The task manager
publishes `task.progress` through the same EventQueue subscription as
`task.finished`. Only the latest quiet `<progress>` stays pending for a task.
It is withdrawn when the task ends.

For GPT-Live client delegations, the Worker can use
`<commentary>The first order shipped. I'm checking the second.</commentary>`
instead when a verified partial result or delay is worth hearing now.
Each commentary is queued separately in memory, even if the text repeats.
The daemon sends them in order before the final result. Neither a later
milestone nor normal completion replaces a pending commentary. Changing
the goal or cancelling withdraws unsent updates for the old goal. Only
the final result survives a process restart.

Text outside the tags on a final turn is the answer. A Worker that
[needs the user to act](human-handoff.md) ends with instructions, not a pause.
Upgrading retires old action prompts and checkpoints without resuming them.

## Task previews

The daemon observes Task Manager lifecycle changes directly. Creating a visible
task adds one conversation row; goal changes and state transitions update it
in place. On startup, pending `task.finished` events can repair interrupted rows
but cannot recreate cleared ones. Progress stays on `task.progress`.

Result cards come from the EventQueue. A task that collected any commits a
`task.result` event together with `task.finished`. The daemon turns it into
conversation rows and settles it once they are saved, independently of the
foreground, which neither calls a tool for a card nor receives its data. Pending
cards therefore survive a restart; clearing history clears them with the queue.

Web and mobile clients read `type: "card"` rows from the normal conversation
history and stream, not from EventQueue. Upsert by `card_id` on replay. Each
row carries `task_id`, `source_tool`, `locale`, `created_at`, `title`, `kind`,
`schema_version`, and `data`. Show `content` as plain text instead
of rendering an unknown kind or schema version. Version 1 supports:

| Kind | Data | Actions |
| --- | --- | --- |
| `task` | Top-level `status`; `data.summary` and `data.handoff` | Mobile: display only. Web UI: open details; confirm before stopping a running task |
| `result` | `data.view`: `file` with `file` metadata, `images` with up to 9 `images` (`file`, optional `source` page), `line` or `bar` with `points` (`label`, `value`) and `unit`, or `list` with `items` (`label`, `detail`; a date without a time means all day) | Open files full screen; swipe through pictures; display tool data inline, with charts also available full screen |

A Worker can call `finish` with `outcome: done` and `preview_files` listing existing `/share` files: one file of any type, or up to 9 JPEG, PNG, WebP or GIF pictures of at most 5 MB each. Save pictures found online to `/share/images` first and give the page each came from as `source`; clients never load them from the original site. Include the data source in static reports; embedded HTML cannot run scripts or load remote resources. Health and calendar queries supply chart points (last 96) and events (first 20) directly. Listing routines shows up to 20 upcoming scheduled tasks in time order, in the phone's time zone or else the configured one. Do not save health or location data in files. Once a task reads either, it shows no file card, even when an updated goal runs it again. Clearing history removes the cards, not the files.

A non-silent Worker task gets one preview when queued. Update that row in
place, showing only creation time, status and one line of task intent. Keep
progress and results out of the preview. A handoff keeps its separate
interactive request. Scheduled plans have no dedicated chat cards or controls.
Treat cards as private conversation data and clear them with conversation history.
