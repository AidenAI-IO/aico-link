# User Agent

The daemon has one User Agent with Classic and Realtime engine adapters.
`input_mode = "stt"` selects Classic and `input_mode = "realtime"` selects
Realtime. There is no rollout flag or alternate foreground implementation.
Both adapters use `sessions/user/` for the displayed conversation and expose
the existing task tools for device work. Realtime requires provider support for
text/context injection; the current Moss adapter does not support that contract.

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
the shared devices.

## Existing task and delivery contracts

Classic exposes the same task schemas and executor as Realtime. Both use
`create_agent_task`, `update_agent_task`, `query_agent_task`, `cancel_agent_task`,
and `response_user_action`. Continuation uses the existing `action_id` and
`goal_revision`; there is no separate confirmation-token protocol.

The existing EventQueue (`realtime-events.json`) owns task outcomes, waiting
actions, acknowledgement, persistence, and recovery. Realtime retains its
existing batching and playback rules. When Classic is idle, its adapter records
pending updates as notice messages and broadcasts them through the existing chat
channel. It uses the same queue and action checkpoints, including context
validation before continuation. There is no second inbox or delivery ledger.

Schedules keep the existing routines manager and tools. Due work uses the
serialized Worker execution lane and its recorded conversation anchor.

## Conversation storage

The canonical foreground conversation is `sessions/user/`. On first Classic
startup, an existing backend conversation is copied only if the user folder has
no conversation. Its transcript attachment paths are remapped; the source is
left intact. An existing user conversation is always retained. There is no old
engine rollback/export mechanism.

Classic and Realtime keep portable messages and tool results when switching
models. Provider-specific continuation fields are removed in a new context
revision. Clearing history drains the input consumer, closes the task manager,
clears the existing queue and conversation stores, and opens a fresh manager.

The refactor reuses the provider, audio, task, schedule, and storage capabilities
already present on main. Provider fixes, new event classes, proactive producers,
and new notification UI are outside this change.
