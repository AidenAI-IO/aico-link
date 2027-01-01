# Schedules and Routines

The Agent `schedule` tool creates one-off tasks and repeating routines. It uses
the MCU's single wakeup countdown and resumes work through the existing backend
runtime. It does not keep an Agent turn open or use a shell sleep to wait.

The daemon installs the tool in every input mode. Realtime delegates schedule
management to a background Worker. Setting a schedule does not require the
phone, even when the future task will use it.

When the user only wants to schedule a single occurrence, the Realtime
helper can mark the delegation with `scope: "single_schedule"`. The background
Worker finishes as soon as it saves the schedule. The setup receipt tells
Realtime when the task is due and whether the MCU confirmed the timer.
It omits the future instruction. The due Worker reports the result.

The normal Worker loop handles requests with multiple reminders, other
immediate work, or unclear scope. A goal change or an unexecuted tool call
also keeps the Worker running. A rejected save can be corrected. The scope
belongs to the delegation and does not change the `schedule` tool interface.

If a background Worker saves a single one-off schedule and finishes without
a setup receipt, look for `schedule_receipt_missing` in the Agent log. The
event links the creator's `task_id` to the saved `routine_id`. INFO with
`reason=missing_scope` means the Worker received no `single_schedule` flag.
WARN with `reason=missing_receipt` means the Worker received the flag but
produced no receipt. The check skips mixed work, skipped tool calls and
goal changes. It records no task text or answers and leaves delivery unchanged.

## Tool interface

Use `action: "list"` before creating a task to check for existing work. The
tool accepts these actions:

| Action | Fields | Behavior |
| --- | --- | --- |
| `create` | `kind`, `task`, either `delay_s` or `run_at`, optional `interval_s` | Save a task in the current backend conversation. |
| `list` | None | Return schedules, statuses, latest results/errors, and the MCU timer error, if any. |
| `update` | `id`, complete replacement `task`, either `delay_s` or `run_at`, optional `kind` and `interval_s` | Replace a stopped or pending schedule, keeping its originating session. |
| `pause` | `id` | Keep a scheduled task without running it. Pausing a running task is refused. |
| `resume` | `id` | Schedule a paused task again. A repeating routine continues at its next occurrence and skips those missed while paused. A one-off task whose time has passed is refused; update it with a new time. |
| `stop` | `id` | Cancel only the running occurrence. A repeating routine stays scheduled; a one-off task becomes `cancelled`. |
| `cancel` | `id` | Cancel future execution and request cancellation if this task is running. |

Creating a schedule requires an explicit `kind` for the work to perform
**when due**:

- `background` runs reminders, calculations and lookups
  with the background tool set and device-free shell. It takes no screenshot
  and does not wait for an active GUI Worker.
- `gui` waits for exclusive device access before starting and holds it for
  the entire occurrence. Use it for phone or app actions.

Omitting `kind` on update preserves the stored kind. Schedules saved by older
versions without a kind keep their original `gui` behavior. Use `update` to
switch them to `background`. Internal `recap` work cannot be scheduled.

For both `create` and `update`, write `task` as a direct instruction for one
occurrence. Include the target, constraints and expected result. Put the
trigger and repetition in the timing fields, not in the instruction. For
example, “remind me to drink water in ten minutes” becomes
`task: "Remind the user to drink water."` with `kind: "background"` and
`delay_s: 600`.

`delay_s` is an integer from 1 to 604800 (seven days). `run_at` is an absolute
RFC3339 timestamp with an explicit timezone. Longer deadlines use successive
MCU countdowns, each no longer than seven days. `interval_s` is 0 or omitted
for a one-off task, or 1–604800 for a repeating routine. Intervals are elapsed
seconds; they are not local calendar rules and do not adjust for daylight
saving time.

For example, continue a shipment check in ten minutes:

```json
{
  "action": "create",
  "kind": "background",
  "task": "Check the public tracking page for shipment BLUE-4821 and report any delivery update.",
  "delay_s": 600
}
```

Run a task every 24 hours, starting at a specified time:

```json
{
  "action": "create",
  "kind": "gui",
  "task": "Open the shopping app on my phone and report any changes to the order status.",
  "run_at": "2026-10-23T09:00:00+02:00",
  "interval_s": 86400
}
```

The existing tool HTTP endpoint also accepts these inputs at
`POST /api/tools/schedule`, using the same request envelope as other tools. A
backend session must already exist. Successful mutations return the routine
under `result`; listing returns an array under `result`. Every successful tool
response includes `timer_error`. A nonempty error means the schedule is saved
but MCU arming or reconciliation has not been confirmed; do not tell the user
that its wakeup is ready. The daemon retries while running. Initial creation
fails if the MCU is unavailable or an independently programmed timer is active.

## Execution and session continuity

The schedule records its `kind` and originating `session_id`. An in-memory
Worker managing a schedule uses the user's conversation as the anchor. Both
kinds resume from a durable copy of the originating conversation, retaining
previous results. The routines manager runs one occurrence at a time.

Session identity survives Agent restarts, including restarts on a later date.
The generated prompt date is refreshed as appended state without replacing the
conversation. Context compaction creates revisions;
scheduled execution follows that lineage rather than reopening an obsolete
transcript. Task boundaries keep a separate conversation identity in session
metadata. When another background task has run meanwhile, scheduled execution
archives that task and restores the latest activated revision of its own
conversation, including compaction and earlier scheduled results. The persisted
revision chain resolves the latest version after restart too; speculative,
unactivated revisions are excluded. Clearing history or a configuration change
that replaces the conversation with a new root makes the old schedule fail
explicitly. It never
recreates cleared history or silently executes in an unrelated conversation.
Create a new schedule in the new conversation to continue there.

The Worker transcript and `schedule(action="list")` retain the result. The
daemon also publishes a `task.finished` event for each completed or failed
occurrence, keyed by schedule ID and due time. Repeating the schedule does not
suppress later reminders. `completed` means the work finished, not that the
user heard it. The [User Agent](user-agent.md) handles delivery; the scheduler
never opens a microphone or synthesizes speech itself.

## Persistence and recovery

State is stored atomically in `<config_dir>/routines/state.json`, including the
event cursor, pending work, schedule/session mapping, and latest result. The
normal configuration directory is `/userdata/agent`. State files have mode
`0600`. No model credentials are stored in them. Config Web configuration reset
cancels every routine, releases the MCU wakeup timer when owned, and persists an
empty routine list while keeping the event cursor.

If loading or recovering the routine state fails, the daemon logs the error and
continues serving HTTP and voice requests without the `schedule` tool. It keeps
the state file intact for inspection and recovery during normal operation. Fix
the reported state or storage problem and restart the Agent to re-enable
scheduling. Loading unchanged state does not rewrite it; persisting recovered
interrupted work still requires writable storage. A Config Web handoff reset is
different: when the routines manager never started but `state.json` still
exists, reset clears the previous user's schedules on disk (preserving the event
cursor and timer ownership when the file is still parseable; rewriting an
unreadable file as an empty unowned state so independently programmed MCU
timers are not cancelled) so a successful reset cannot leave their tasks
visible after restart.

The normal lifecycle is:

```text
scheduled -> queued -> running -> completed
                              -> scheduled (next repetition)
                              -> failed
running -> scheduled (stopped repetition)
scheduled / queued -> paused -> scheduled
scheduled / queued / running / paused -> cancelled
running at shutdown/restart  -> interrupted
```

A paused routine is persisted with status `paused` and does not hold the MCU
timer. `update` also reschedules it. Firmware without `pause` leaves such a
routine stopped, because it only arms `scheduled` ones.

The MCU wake event (`rtc_timer`, source code 4) makes due work eligible for
execution. ASR and other wake sources do not run schedules. Cursor advancement
and queued work are persisted together before execution. Startup also confirms
the hardware timer: a previously armed, now-expired countdown can recover a
lost event. The host clock alone never dispatches a task while MCU state is
unavailable.

Multiple schedules share the earliest countdown. Reconciliation reads the
live timer before changing it, so normal polling, Agent restart, and a lost SET
response do not restart a matching countdown. Cancelling or postponing the
earliest task may leave an earlier harmless wake; only due tasks execute.
The HTTP MCU timer mutation endpoints return `409 CONFLICT` while routines own
the timer. Direct UDS clients must respect this ownership too; the MCU protocol
has no per-client timer lease.

Repeated wake delivery does not rerun a completed occurrence. A delayed routine
runs once and skips missed intervals, preserving its original cadence. A failed
run stops the routine until it is explicitly updated. A graceful shutdown during
execution records `interrupted` and retains any partial result. Recovery after a
crash also marks unfinished execution as `interrupted`. Neither automatically
replays potentially completed device actions. Inspect the session before
updating that routine. This also applies to a running occurrence waiting for
device access; work still in the queue survives restart.
These rules do not promise exactly-once external side effects.

The MCU countdown is not a battery-backed calendar alarm and does not survive
loss of MCU power. Persisted schedules are reconciled when the Agent and MCU
become available again. The Agent does not power off or flash the device to
schedule work. See [MCU service](../04-services/mcu-service.md) for the hardware
wakeup and event-delivery limits.

## System routines

Agent services can own one hidden **system routine** each, identified by an
owner name such as `feed` (the [proactive feed](proactive-feed.md)). A system
routine is only a deadline that shares the single MCU countdown with the
user's schedules:

- It never appears in the `schedule` tool or `List`, and the tool cannot
  update or cancel it.
- `SaveSystem(owner, run_at)` keeps one entry per owner; saving again moves
  its deadline.
- When the MCU wake makes it due, the routine is marked completed and the
  owner's handler is called instead of the scheduled-task runner. No
  conversation turn runs. The handler usually saves the next deadline.
- `CancelSystem(owner)` releases it. Clearing routines also clears system
  routines.

The `owner` field is persisted in `state.json`; user schedules omit it. A system routine's task is `system:<owner>` and it has no originating session. A firmware without system routines treats them as user schedules: it fails them for the missing session and writes them back without `owner`. On load, a routine without a session whose task is `system:<owner>` gets its owner back, and each owner keeps one deadline, a scheduled one first.
