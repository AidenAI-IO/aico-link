# User Agent

The daemon has one User Agent with Classic and Realtime engine adapters.
`input_mode = "stt"` selects Classic and `input_mode = "realtime"` selects
Realtime. There is no rollout flag or alternate foreground implementation.
Both adapters use `sessions/user/` for the displayed conversation. Classic runs
with the main model and the complete runtime-filtered agent tool catalog. Realtime
uses a separate provider-facing voice catalog; in backend mode it exposes task
coordination tools, while direct-tool mode transfers the supported runtime tools
into the realtime session. The shared Worker manager does not override this
choice. Moss Live follows the same `use_backend_agent` setting as other
providers. It can announce queued Worker results and system reminders without
supporting typed chat or replaying conversation history.

## Ownership

`internal/useragent.Controller` serializes foreground admission, cancellation,
and mode changes. An interrupted request retains admission until its engine
returns. Configuration preparation waits for that boundary before replacing
input resources; failed preparation keeps the current mode.

The daemon owns one `agenttask.Manager` across engine changes. Workers reuse the
existing Runtime execution engine, tool implementations, memory services, Phone
Bridge, schedules, and telemetry. Each task stores its execution context under
`sessions/workers/<task_id>/`; device work stays serialized. Replacing the
foreground engine does not cancel a Worker or give it the user's conversation.
Hardware configuration changes wait for active Worker execution before replacing
the shared devices. Schedule creation and archive recall use the executing
conversation; Worker interaction controls cannot end the foreground session.

## Foreground tool surfaces

The unified controller does not make the two engine tool lists identical.
Classic keeps the pre-refactor backend agent surface: each run resolves the
complete runtime-filtered catalog, including device control, shell, search,
MCP, memory, scheduling, and configuration tools that are available on the
current platform. This catalog is resolved by `Runtime.runTools()` so hardware
and bridge changes are reflected at the next run.

Realtime uses provider-neutral voice schemas because realtime providers have a
different tool-call and media contract. Backend mode exposes the compact memory,
conversation-control, and task-coordination set. Direct-tool mode adds the
runtime tools that the provider can execute and excludes tools that cannot carry
their results through the realtime protocol. The two modes therefore share task
execution contracts where applicable, but do not share an identical foreground
tool list.

Classic adds current state and relevant memory to each user turn. For a
fresh screenshot before the first device command, Classic briefly acquires
device permission and releases it before waiting for the model. If the user
adds an instruction after Classic has acquired the device for the turn,
Classic takes a fresh screenshot under the same permission and keeps it
until the turn ends. If a Worker holds the device, Classic skips the
capture and keeps the text state. A user-supplied image also skips
capture. Realtime keeps its own session context without this per-turn
state injection.

GUI Workers hold the shared device permission for each execution segment,
including observation and subsequent actions. A paused Worker releases it and
acquires it again when resumed. Classic tries to acquire the same permission on
its first `device-cli` command and holds it until the turn finishes. If a Worker
already holds it, the command returns `device_busy` with the owner's `task_id`
and does not access the device. Conversation and non-device tools can continue.

## Existing task and delivery contracts

Classic and Realtime backend mode expose `create_agent_task`,
`update_agent_task`, `query_agent_task`, `cancel_agent_task`, and
`response_user_action`. Classic executes ordinary requests directly and only
creates a task for work that should continue outside the current turn, such as
an explicitly requested background lookup. Realtime backend mode delegates
ordinary device work and lookups as well. In either mode, acceptance is not
completion, and continuation uses the existing `action_id` and `goal_revision`.

If `query_agent_task`, `cancel_agent_task`, or `update_agent_task` cannot find
the supplied `task_id`, the error includes a `tasks` array of candidate IDs,
statuses, and short prompts. Query and cancel list outstanding work, including
results awaiting delivery. Update lists only tasks that can still take a new
goal. The list is empty when no candidates remain. Omitting `task_id` on a
query still requests the normal outstanding-work report.

The persistent EventQueue (`realtime-events.json`) holds Worker and scheduled
outcomes and requests for user action. An active Realtime session, including a
text-only session, handles events using its existing batching and playback
rules. Classic records notices and broadcasts them to chat during an active
voice session or after a foreground turn. When a TTS provider and a playback
route are configured, Classic also plays the first sentences of each result,
requests for the user's action first, and treats a result as
delivered only after it played. A result that was cut off or failed to play
stays in the queue and is tried again after a delay; an ordinary result that
fails three times counts as delivered, while a request for the user's action
keeps being retried. Without a speaker the notice is the delivery. Classic
does not open a voice session for this. Results that arrive while a voice
session is listening are told inside that session, and the user can speak
over them: the words decide, as in Realtime, whether a result is told again,
only asked about, or dropped. Results that finish close together are told in
one telling.

In standby, the daemon tries a local `notification_send` through Phone Bridge
without opening the app or starting a conversation. When Classic cannot speak,
a successful app reply settles a result; a user action is marked prompted but
still needs confirmation. When Classic can speak, the notification does not
replace playback: the result stays queued until it has been spoken. If no
route is available or delivery fails, the event waits in the queue. An
in-flight attempt is stopped and checked before the session takes over. It
uses the same queue and action checkpoints, including context validation
before continuation. There is no second inbox or delivery ledger.

Schedules keep the existing routines manager and tools. Due work uses the
serialized Worker execution lane and its recorded conversation anchor. Context
copies are installed only after the complete copy is durable.

## Conversation storage

The canonical foreground conversation is `sessions/user/`. On first Classic
startup, an existing backend conversation is copied only if the user folder has
no conversation. Its transcript attachment paths are remapped; the source is
left intact. An existing user conversation is always retained. There is no old
engine rollback/export mechanism. Interrupted imports resume cursor transfer
before memory consumers start, and abandoned import copies are removed on
startup or history clear. Identity metadata from a realtime startup without a
transcript is retained when Classic imports history.

Classic and Realtime keep portable messages and tool results when switching
models. Provider-specific continuation fields are removed in a new context
revision. Clearing history drains the input consumer, suspends the shared task manager,
clears the existing queue and conversation stores, and reattaches a reopened
queue. A transient queue reopen failure keeps the suspended manager paused and
retries automatically before restarting drained input listeners. Classic keeps
pending acknowledgements between delivery attempts to avoid repeating a notice
when its queue acknowledgement temporarily fails.

Artifact cleanup reuses the existing retention rules for backend, user, and
Worker contexts, discovering new Worker folders at cleanup time. Raw HTTP log
cleanup protects the active conversation of the Runtime that owns the monitor.

The refactor reuses the provider, audio, task, schedule, and storage capabilities
already present on main. Provider fixes, new event classes, proactive producers,
and new notification UI are outside this change.
