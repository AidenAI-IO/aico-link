# User Agent Refactor Design

Status: target design with a staged, default-off implementation. See
[Unified User Agent](user-agent.md) for implemented behavior, enablement,
recovery, and remaining rollout gates.
Baseline: `origin/main` at `43c17e9be`, inspected on 2026-12-03.

## 1. Decision and scope

Keep one User Agent, one user conversation, and one foreground control plane
across Classic and Realtime modes. Replace only its conversation engine:

- **Realtime engine:** a realtime model with its provider-specific session.
- **Classic engine:** VAD + turn detection + STT + LLM + TTS.

Both engines accept audio streams, text, and supported images through the same
contract and emit the same semantic events and audio frames. A daemon-owned
Worker service executes delegated work in either mode with independent task
contexts. Changing the engine must preserve user history, running tasks, pending
confirmations, and undelivered notices.

The input is the supplied **Aico Personal Agent Architecture Design** document
(sections User Agent, Worker Agent, Events, and Timer). Its requirements are:
engine-independent User Agent input/output; three Worker task classes and their
compatibility; stable prompts/tools per task class; and delivery rules for
`AGENT_NOTICE`, `USER_NOTICE`, and `USER_CONFIRM`. The Go APIs, storage migration,
switch transaction, admission rules, and implementation phases below are proposed
implementation decisions. The source does not specify those details.

The initial implementation includes a common User Agent, both engines, shared
user context, background execution in both modes, and task/event compatibility.
Full Worker concurrency, PA Memory recap logic, proactive policy, hidden timers,
and continuous video input are follow-on work. Define their integration seams
here so the initial refactor does not need another lifecycle redesign.

## 2. Current implementation and gaps

Paths in this document are relative to `src/agent/` unless linked otherwise.

| Current owner | Observed behavior | Required change |
| --- | --- | --- |
| [`cmd/daemon/config_lifecycle.go`](../../src/agent/cmd/daemon/config_lifecycle.go), `inputLifecycle.startVoice` | Selects separate Classic/Realtime loops. Creates and closes `agenttask.Manager` inside the Realtime branch. | Input lifecycle owns input/media resources; the daemon owns the User Agent and Worker service independently of mode. |
| [`cmd/daemon/main.go`](../../src/agent/cmd/daemon/main.go), `runClassicConversation` | Classic voice runs through `agent.Runtime`; typed chat also uses that runtime. | Run foreground Classic inference through a dedicated engine using the user conversation. |
| [`cmd/daemon/realtime_wakeup.go`](../../src/agent/cmd/daemon/realtime_wakeup.go), `runRealtimeSession` | Coordinates provider events, tools, history replay, admission, cancellation, playback, task reports, and standby. | Extract provider adaptation from shared foreground policy in small steps. |
| [`internal/agent/runtime.go`](../../src/agent/internal/agent/runtime.go), `WebContextDump` / `WebContextWindow` | Realtime displays `sessions/user`; Classic displays the runtime's `sessions/backend`. | Display one User Agent history in both modes. |
| [`internal/agent/config_apply.go`](../../src/agent/internal/agent/config_apply.go) and [`context_manager_bridge.go`](../../src/agent/internal/agent/context_manager_bridge.go) | Backend model changes rotate both backend and user context; user identity fingerprints the backend model. | Give user conversation identity an explicit owner independent of engine/provider identity. |
| [`cmd/daemon/agent_task_runner.go`](../../src/agent/cmd/daemon/agent_task_runner.go) | Adapts queued work to the same runtime, with `WaitForIdle`, steering, partial cancellation results, and user-action hooks. | Reuse lifecycle semantics with task-scoped execution and no foreground preemption. |
| [`internal/agent/server.go`](../../src/agent/internal/agent/server.go), [`realtime_chat.go`](../../src/agent/internal/agent/realtime_chat.go) | Selects a realtime text bridge when installed; that path rejects attachments. Other chat uses `Runtime.Run`. | Route chat through a stable User Agent facade; negotiate attachment capability explicitly. |
| [`internal/agent/voice_notification.go`](../../src/agent/internal/agent/voice_notification.go) and [`internal/agenttask/manager.go`](../../src/agent/internal/agenttask/manager.go) | Separate notification and task-result delivery machinery; task state is in memory. | Feed a shared domain-event inbox while preserving existing task IDs and acknowledgements during migration. |
| [`internal/stream/event.go`](../../src/agent/internal/stream/event.go), [`realtimevoice/stream_bridge.go`](../../src/agent/internal/agent/realtimevoice/stream_bridge.go) | Already provides semantic events, correlation IDs, epochs, and a provider bridge; PCM uses a separate media path. | Reuse these contracts rather than introduce a second public event protocol. |

See the current behavior in [Foreground and Background Agents](foreground-background-agents.md),
[Agent Context Lifecycle](context-lifecycle.md), [Realtime Voice](realtime-voice.md),
and [Schedules and Routines](schedules-and-routines.md). These remain descriptions
of the existing implementation until the corresponding phase ships.

## 3. Target architecture and ownership

```mermaid
flowchart TB
    Inputs["HTTP / App / Browser / Device audio"] --> UA
    subgraph UA["User Agent — stable conversation owner"]
        Core["Admission, turns, cancellation, mode switching"]
        Context["User context and history projections"]
        Inbox["Domain-event inbox and delivery policy"]
        Engine["ConversationEngine interface"]
        Core --> Context
        Inbox --> Core
        Core --> Engine
    end
    Engine --> RT["Realtime engine / realtimevoice providers"]
    Engine --> Classic["Classic engine / VAD, turn detection, STT, LLM, TTS"]
    RT --> Output["Semantic stream + PCM / shared playback"]
    Classic --> Output
    Output --> UA
    UA -->|"Task service tools"| Workers["Daemon-owned Worker service"]
    Timer["Timer / routines / internal producers"] --> Workers
    Workers -->|"Task events"| Inbox
    Monitor["System monitor"] --> Inbox
    Workers --> TaskContext["Separate context per task"]
```

| Component | Owns | Lifetime |
| --- | --- | --- |
| User Agent controller | Conversation ID, logical turns, input admission, engine epoch, cancellation, user-tool dispatch, event delivery coordination | Daemon/user identity; survives engine replacement and standby |
| Conversation store | User transcript, compaction lineage, committed event IDs, artifact references | Persistent |
| Engine | Model/STT/TTS state, provider connections, local turn detector and native event translation | One engine epoch |
| Media controller | Recording/playback route, negotiated formats, mute state, audio sequence, playback receipts | One media session; text sessions open no audio device |
| Worker service | Task queue, execution state, goal revisions, per-task contexts and resource leases | Daemon; independent of input mode and media sessions |
| Shared runtime services | Phone Bridge, tool backends, memory stores, skills, storage monitor, configuration | Daemon |

The User Agent serializes control transitions; network requests and inference
run asynchronously. No provider callback writes user history directly. Engines
propose normalized transcript changes; the controller commits them and publishes
the corresponding history updates. Shared services must be injected: constructing
a second complete `Runtime` would duplicate device, memory, monitor, and shutdown
ownership.

## 4. Public facade and engine contract

Use two interfaces: a stable application-facing `UserAgent`, and a replaceable
`ConversationEngine` behind it. `realtimevoice.Session` remains the lower-level
provider interface; it is insufficient as a User Agent interface because it does
not own durable history, event delivery, or Classic execution.

The following is an API sketch. Referenced contract types are new design types,
not declarations already available in the repository.

```go
type UserAgent interface {
    Activate(context.Context, InteractionConfig) (InteractionReceipt, error)
    Submit(context.Context, UserInput) (InputReceipt, error)
    Publish(context.Context, DomainEvent) error
    Interrupt(context.Context, CancelRequest) error
    EndInteraction(context.Context, InteractionEnd) error
    SetMode(context.Context, ModeRequest) (ModeResult, error)
    Close(context.Context) error
}

type EngineFactory interface {
    Open(context.Context, EngineConfig, ContextSnapshot) (ConversationEngine, error)
}

type ConversationEngine interface {
    Capabilities() EngineCapabilities
    Push(context.Context, EngineInput) error
    Interrupt(context.Context, CancelRequest) error
    Events() <-chan EngineEvent
    Close(context.Context) error
}
```

The controller receives an event sink and audio sink at construction. Existing
HTTP/NDJSON, WebSocket, Live Activity, and semantic SSE adapters consume those
outputs. Engines have one event reader; broadcast happens after normalization.
Keep existing chat request IDs, NDJSON `done`/`error` payloads, cancellation
endpoints, task endpoints, and history cursor/reset behavior at those adapters.
The inspector's task availability follows Worker service availability in both
modes, replacing its current Realtime-only enablement rule.

| Contract | Required semantics |
| --- | --- |
| Interaction configuration/receipt | Select text/audio channel and device/browser route, negotiate media capabilities, and return a media-session ID. Device wakeup and browser start call `Activate`; typed submission may activate a text interaction automatically without replacing an active audio route. |
| `UserInput` | Tagged `text`, `image`, `audio_frame`, or `audio_end`; input ID, source, media-session ID, client sequence, capture time, and exactly one matching payload. Text may carry image references as one atomic input. |
| Text/image payload | Start from existing `TurnInput` and `InputAttachment` semantics, moving reusable DTOs to a dependency-free contract package. Use managed artifact IDs, MIME type, dimensions, and optional caption; never accept arbitrary paths through this API. |
| Audio payload | Reuse `stream.AudioFrame` and its format/sequence metadata. `audio_end` ends a submitted recording, not necessarily a provider-VAD turn. Route/engine adapters own resampling. |
| `InputReceipt` | Admission acknowledgement, input ID, and turn ID if one exists. Audio frames may remain associated with an input stream until turn detection commits a turn. Acceptance is not completion. |
| `EngineInput` | User input, context item, transcript-commit acknowledgement, tool result, or response-start command. Distinguish engine input kinds; an injected event must never masquerade as user speech. |
| `EngineEvent` | A typed semantic proposal or an audio frame; includes engine epoch and turn/response/call correlation. A transcript proposal carries an idempotent commit key. Raw PCM stays outside serialized semantic events. |
| `EngineCapabilities` | Audio/text/image support, replay fidelity, turn authority, client commit, interruption acknowledgement, and tool continuation. Derived from existing provider capabilities where possible. |
| `CancelRequest` | Target turn/response, reason, and played-audio cursor. Cancelling a foreground turn never implicitly cancels Worker tasks. |
| `InteractionEnd` | Normal standby drains the final response; explicit stop cancels foreground output. Both release interaction resources and retain conversation/inbox/Workers. Existing stop-with-tasks behavior explicitly calls the task service as a separate operation. |
| `ModeRequest` | Expected configuration revision and target engine configuration. Result reports applied/failed revision and effective mode. Concurrent updates follow existing configuration serialization. |

`Submit` returns after validation and bounded admission, without waiting for a
model response. Each admitted typed request gets exactly one terminal outcome
while the daemon remains alive; a crash is recovered as interrupted/unknown,
never inferred as successful. A disconnected HTTP subscriber does not cancel
work. Explicit cancellation continues to use the existing cancel endpoint.

Deduplicate typed inputs by conversation and input/request ID. A retry with the
same payload returns the existing receipt/status; a conflicting payload fails.
Commit the admitted text/image input and its IDs before acknowledging it. Raw
streaming frames are not individually persisted; their receipt only confirms
bounded media admission. On recovery, committed inputs without a terminal
record are interrupted/unknown and are not executed again automatically.

Use separate bounded media and control queues. Process cancellation and shutdown
without waiting behind queued PCM. Reject typed input with an explicit busy or
capacity error before acknowledging it. Audio overflow emits a discontinuity and
resets the affected segment rather than producing a silently corrupted turn.
Observer backpressure must not block control processing: disconnect slow
observers and let them reconcile through history.

Reject unsupported images before admission/persistence. Do not silently reduce
them to captions. The interface is common even when a selected provider supports
fewer modalities. During an engine switch, do not replay or reinterpret raw audio
that was partly submitted to the old engine; report an interrupted input segment
and let the user retry. Continuous video is a later capability.

## 5. Engine implementations and tool boundary

**Realtime:** wrap `internal/agent/realtimevoice` and retain its managed format
conversion, optional turn commit, provider interruption, tool-result, and replay
capabilities. Preserve provider-authoritative VAD/interruption semantics. Local
energy activity must not become a committed user turn for providers that own
that decision. Move common admission/history/delivery policy out of
`runRealtimeSession` incrementally; do not rewrite the provider implementations.

**Classic:** wrap the existing continuous voice path, `TurnDetector`, streaming
STT, AgentLoop, and TTS. Typed input skips VAD/STT; text-only sessions also skip
TTS and audio initialization. Produce the same turn, transcript, response, tool,
and playback events as Realtime. An AgentLoop result completes generation; TTS
completion plus playback drain completes spoken delivery.

Both implementations get the same **User Agent tool catalog**: current time,
user memory recall/save/forget, session recall, audio volume, task
create/query/update/cancel, confirmation response, scheduling management, and
end-conversation. Preserve existing tool names such as `create_agent_task` and
`response_user_action` at the compatibility boundary.

The controller validates foreground tool proposals against the active epoch
and catalog, commits the call, and then dispatches it once per scoped call ID.
Commit its result before supplying it back to the engine. The engine waits for
transcript-commit acknowledgements before issuing a model request that depends
on those changes. Classic AgentLoop receives an injected transcript-write port
implementing the same handshake. Cancellation closes unfinished foreground
tool pairs with an interrupted/unknown result; it never invents success or
repeats a side effect merely to recover a missing result. Provider replay may
restore tool records but cannot dispatch them as new calls.

Direct device actions and long-running work go to Workers in both modes.
Classic foreground inference must not reuse the old backend's unrestricted
tool catalog or execution gate. Extract an execution session with injected
context, role profile, tools, model, and sinks from the current runtime. The
shared service container supplies backends but does not supply a shared
conversation or a global foreground/Worker preemption gate.

Changing Classic from direct device execution to delegation is a deliberate
behavior change. Ship it only once its task tools, task-result reporting, user
action handoff, and inspector paths have parity with Realtime.

## 6. Context continuity

`sessions/user` becomes the authoritative user conversation in both modes.
Workers use task-scoped contexts; full Worker tool traces never enter the user
transcript. The existing JSONL, metadata/revision, and artifact mechanisms remain
the storage foundation. This refactor does not require a second complete event
log or a database migration.

Separate these identities:

- `conversation_id`: stable across mode/provider changes; reset by an explicit
  conversation reset or user identity replacement.
- Transcript revision/session ID: changes for compaction or other rewrites;
  existing history pagination reports `reset` when its cursor is invalidated.
- Engine/session epoch: changes on engine replacement or provider reconnect.
- Turn/response/output epoch: scopes requests, responses, interruption, and
  late-output rejection, using the existing stream identity fields.

Store provider-neutral user/assistant messages, complete foreground tool
call/result pairs, image/artifact references, domain-event items, and interruption
notices. Keep provider-specific reasoning signatures, response continuation IDs,
and audio handles in an engine-local sidecar. They cannot be replayed into a
different model as if they were portable context.

Engines receive a budgeted projection of the same committed transcript:

1. A shared role/profile/tool-policy version and stable conversation facts.
2. Any active compaction summary plus a recent window of complete turns and
   tool pairs. Use current replay defaults initially: latest 10 user turns,
   with conversations older than 30 minutes rendered as reference history.
3. Current time and task/confirmation state, marked as runtime facts.
4. Pending domain-event references with their delivery state.

Projection size follows each model's context budget. A lower budget may compact
or omit old material through the existing recall path; it must not create a new
conversation. Validate replay fidelity before applying an engine that cannot
restore required context. Reject that switch explicitly instead of opening an
empty conversation. Opaque provider data stays engine-local; portable evidence
and summaries stay available to both implementations.

Persist final user transcripts once and update partial transcripts only in the
live projection. If audio produced no usable transcript, record that the input
was untranscribed/interrupted; do not invent text during a switch. Generated
assistant text and heard speech have separate status. A cancelled answer may
remain in history as interrupted, with its heard boundary, without pretending
the full generated text reached the user.

`GET /api/history`, chat results, memory recall, and context inspection read the
same user-store facade in both modes. Apply compaction and history clearing
through the single writer. A history clear invalidates old delivery claims and
the running engine; retained pending external events receive a fresh context
projection under their existing event IDs. It does not cancel delegated work
unless the caller explicitly requests task cancellation.

## 7. Mode switching as a transaction

Distinguish engine mode (`classic` / `realtime`) from interaction channel
(`text` / `audio`) and audio route (`device` / `browser`). Existing `input_mode`
values remain configuration aliases: `stt` maps to Classic and `realtime` maps
to Realtime. Preserve provider inference and `-classic-voice=false`: Classic
text chat must work without VAD, STT, microphones, or speakers.

Use the existing configuration prepare/commit/rollback mechanism. A normal
switch waits for a safe turn boundary and playback drain. If the boundary is
not reached before the apply deadline, fail the switch and keep the effective
mode. Do not quietly cancel the user or change the persisted effective mode.
An explicit stop/cancel followed by a mode change can reach the boundary sooner.

```mermaid
sequenceDiagram
    participant Config as Configuration
    participant UA as User Agent
    participant Old as Old engine
    participant Store as User store
    participant New as New engine
    Config->>UA: Prepare target revision
    UA->>UA: Gate new turns; wait for safe boundary
    UA->>Old: Quiesce; settle tools and playback
    UA->>Store: Commit transcript and delivery checkpoints
    UA->>New: Open with committed context snapshot
    New-->>UA: Ready with negotiated capabilities
    UA->>UA: Commit mode; advance engine/output epochs
    UA->>Old: Close
    UA-->>Config: Applied revision
```

Preparation may validate credentials, helpers, tools, and model capabilities
before the boundary. A candidate may connect and replay while the old engine
is quiescent, but must neither consume live microphone input nor generate
output before commit. Providers that cannot stage a silent candidate use
close/open followed by reopening the previous engine if preparation fails.

On failure, release candidate resources and restore the previous engine from
the committed snapshot. If that reopen also fails, keep the conversation and
effective configuration, enter a recoverable unavailable state, settle pending
requests with errors, and allow retry. Never run both engines as active output
producers. Tag candidate events with its epoch and suppress all pre-commit
output. Old engine output after commit is stale even when its response ID is
missing. Worker execution and the event inbox continue throughout the switch.

Audio routes remain controller-owned. Reuse a live route where formats permit;
negotiate/resample through the existing media layer when they differ. Switching
mode must not change mute state or open a microphone for a text session.

## 8. Foreground cancellation, standby, and lifecycle

Maintain separate state machines rather than combine every concern into one
large enum:

| Scope | Principal states |
| --- | --- |
| Interaction | standby → active → ending/draining → standby |
| Turn | admitted → collecting/committed → responding → completed/failed; responding → cancelling → cancelled |
| Engine | opening → ready → quiescing → closed; opening/ready → unavailable/reconnecting |
| Notice delivery | queued → claimed → context committed → announced/awaiting confirmation → delivered/resolved |

Interruption invalidates the output epoch immediately, stops local playback and
foreground tool execution, and requests engine cancellation. Retain admission
ownership until a terminal acknowledgement or a bounded close/recovery. Preserve
the current 60-second response no-progress watchdog and separate 30-second
foreground tool timeout as initial defaults. Input audio activity cannot renew
the response deadline; late output cannot renew a cancellation deadline.

`response.terminal` is generation completion, not proof of hearing. Keep
playback drain and mute status as separate receipts. `end_conversation` drains
the farewell before standby; new user engagement abandons the pending ending.
Worker reports stay queued during that ending. Standby releases engine/media
resources as needed while retaining the User Agent conversation and inbox.

Terminal Worker reports retain the existing one-wake-attempt-per-batch policy;
an unsuccessful report is queued for later activation rather than spinning up
sessions repeatedly. Pending user confirmations do not wake audio on their own.
Ordinary monitor notices follow explicit severity/quiet-hours policy in later
work; this refactor must not enable new unsolicited wakeups.

## 9. Worker service integration

Move Worker ownership out of `inputLifecycle.startVoice` before enabling Classic
delegation. Keep the existing task manager API and one execution lane first,
then introduce task classes and independent contexts. A mode switch cannot call
`Manager.Close`. Only daemon shutdown, explicit task cancellation, or a task's
own deadline ends work.

The target compatibility is:

| Running / new | RecapTask | BackgroundTask | GUITask |
| --- | --- | --- | --- |
| RecapTask | Exclusive | Allowed | Allowed |
| BackgroundTask | Allowed | Allowed | Allowed |
| GUITask | Allowed | Allowed | Exclusive |

These are compatibility rules, not unbounded parallelism. Begin with a bounded
worker budget of one; raise it only after task isolation, memory-store mutation
coordination, and device leasing pass validation on the board. Use one recap
lease per user and one GUI lease per controlled device; multiple BackgroundTasks
may run only within the configured budget. Resource-blocked tasks must not block
eligible tasks of another class when parallel dispatch is enabled.

Each task gets its own context, role/tools profile, cancellation scope, model
snapshot, and goal revision. Resume a paused/steered task in that context. A new
unrelated task starts a new context. GUI actions require a scheduler-issued
device lease, including access through `shell`, `device-cli`, skills, and MCP.
Background/Recap profiles expose an explicit non-device allowlist; unrestricted
shell or unknown tools require GUI classification. Prompt instructions alone
cannot enforce task compatibility. Recap memory writes validate the source
revision so a concurrent `save_memory` is not overwritten by stale analysis.

A GUITask waiting for `USER_CONFIRM` retains its device lease even though its
execution goroutine yields and releases its execution slot. This blocks other
GUITasks for that device, as the source design requires; Recap and Background
work remain eligible. Confirmation
response, goal replacement, cancellation, and shutdown reconcile that lease.
Goal replacement invalidates the old confirmation token before resuming work.
Releasing a device lease requires active device calls to have returned; a tool
ignoring cancellation must not overlap the next task's device operations.

Use the user-configured main model for Workers initially. Fix SystemPrompt and
Tools per task class/profile version; put task-specific goals and context in
user messages. Resolve class from required tool capabilities; preserve old
`create_agent_task` callers by defaulting unclassified legacy work to GUITask.
Provider prefix-cache behavior is measurable optimization, not a correctness
dependency. KV-cache keepalive is deferred until measurements justify its cost.

Retain task IDs, replacement-goal semantics, latest-wins steering, applied
revisions, partial successful-step reports on cancellation, timelines, and
queue reorder/conflict behavior. Per-class dispatch later requires additive
class/blocked-reason fields in the inspector; keep existing endpoints working.
The current task manager is volatile. Mode survival does not imply crash-resume:
on restart, unresolved tasks are interrupted/lost until durable task recovery is
implemented, and device actions must never be automatically replayed.

## 10. Domain events and delivery

Use one inbox for external facts entering the User Agent. This is distinct from
the existing semantic output stream: `stream.Event` describes observations for
clients, while `DomainEvent` carries a fact with delivery obligations. Publish
inbox/delivery changes through that existing stream as additive projections.

An event needs `event_id`, `occurred_at`, `source`, `type`, `payload_version`,
typed `payload`, `delivery_class`, `conversation_id`, and optional task ID,
goal revision, dedupe key, and confirmation token. Examples are `task.finished`,
`task.cancelled`, and `monitor.storage_alert`. Model-facing content is tagged as
an external event, escaped from structured data, and never promoted to system
instructions. Private Worker outputs retain existing timeline redaction.

| Class | Context / presentation | Completion rule |
| --- | --- | --- |
| `AGENT_NOTICE` | Append event context and a collapsed notice; speaking is optional. | Durable context append completes delivery. |
| `USER_NOTICE` | Append context and show a Notice Card; speak in an audio interaction. | Text: durable context append. Audio: complete announcement response and confirmed playback drain. Muted, interrupted, or failed audio remains pending. |
| `USER_CONFIRM` | Append context and show a Confirm Card; announce when appropriate. | Only a matching explicit user response resolves it; context append or playback alone cannot resolve it. |

Keep event ingestion, context commit, announcement, and resolution separate.
Persist pending events and delivery receipts in a small versioned inbox ledger
under `sessions/user/`, scoped to the conversation root. Reuse atomic-file writes
and current transcript metadata. Persist ingestion before `Publish` succeeds.
Producers retry publication with the same event ID until accepted; old task
delivery remains authoritative until its adapter has a successful inbox
receipt. A volatile task that is lost before publication still has unknown
outcome after a process crash; the inbox does not imply durable task execution.
Context items carry event IDs, allowing recovery to reconcile a crash between
transcript append and receipt update without inserting the event twice. Delivery
attempt IDs and engine/output epochs reject receipts from a superseded response.
Claims are leases: engine failure or switching releases unresolved claims.

This provides idempotent context insertion and at-least-once announcement.
Audio heard immediately before a crash can be announced again if its receipt
was not persisted; exactly-once hearing is not promised. Do not apply an opaque
three-attempt counter as proof that a user heard required information. Keep
failed required notices pending/deferred and visible in the card. This changes
the legacy task-result delivery fallback and needs a dedicated acceptance test.

For task completion, default to `USER_NOTICE`; internal memory maintenance
normally produces `AGENT_NOTICE`; a handoff produces `USER_CONFIRM`. A confirm
response includes event ID/token, task ID, goal revision, and user response.
Reject duplicate, stale, or terminal-task responses. Adapt legacy
`response_user_action(task_id, user_message)` by resolving exactly one current
confirmation for that task, then validating its current token/revision under
the manager lock.

Notice/Confirm card fields are additive: event ID, delivery class/state, and
confirmation token. Negotiate richer presentation with the Web UI and companion
App; older clients receive the existing notice text and task-action flow.
Keep these cards as projections of one inbox item so fallback presentation does
not create a second delivery or bypass confirmation validation.

Inject report batches only at an idle boundary with no live speech, active
response, pending typed input, cancellation, or farewell. Preserve the current
500 ms sliding debounce for terminal reports. Re-resolve claimed task state
immediately before injection so a cancelled announcement or superseded goal is
not reported. On barge-in, persist the interruption and requeue unresolved
delivery; apply the existing interrupted-report decision using the new user
utterance before retelling or dismissing it. Explicit dismissal is a recorded
resolution, never a fabricated heard receipt. A text client may display the
card for a pending audio notice; that does not fabricate an audio receipt.

## 11. Timer, schedules, and existing memory maintenance

The User Agent manages schedule definitions through a lightweight tool. Timer
expiry assembles a versioned task-class profile plus the occurrence's task input
and enqueues it in the Worker service. Timer execution cannot call the foreground
engine or wait for the User Agent to become active. Results return as events.
Hidden recap/proactive schedules use the same task service with an internal
origin and separate visibility; their policy is follow-on work.

The current scheduler resumes an originating backend session. Do not silently
reinterpret persisted schedules as tasks in an arbitrary new context. Preserve
its MCU wakeup, occurrence deduplication, lineage, cancellation, and interrupted
recovery semantics. Keep existing schedules on a serialized compatibility runner
until an explicit versioned migration records their context anchor. That runner
must enter the same Worker dispatch budget and GUI lease as other device work;
it cannot bypass task admission by calling the old runtime independently. New
Worker-backed occurrences get their own task context with a bounded referenced
snapshot.
Cleared or unavailable anchors fail explicitly; never resurrect cleared history.

Existing Episode/MemoryWorker maintenance remains active initially. Do not also
schedule the same maintenance as RecapTask. Transfer each producer with an
idempotent source cursor and exclusive ownership before enabling its new recap
schedule. This work does not modify MCU firmware or program new hardware timers.

## 12. Storage migration and rollout safety

Perform migration at a quiescent startup/configuration boundary. Record the old
effective mode before applying any new mode. Do not choose the source transcript
from the requested target mode.

1. Write a migration manifest with source revision, previous effective mode,
   referenced artifacts, destination, and phase. Retain the original files.
2. For existing Realtime installations, adopt `sessions/user` as the canonical
   source. Preserve its foreground tools and task references; keep backend
   traces in the legacy archive.
3. For existing Classic installations, copy the active backend conversation to
   a candidate user revision, retaining complete tool pairs, attachment/result
   references, and compaction ancestry. Historical direct device calls remain
   evidence; the new foreground catalog cannot execute them directly.
4. If both roots contain history, choose the previously displayed conversation.
   Keep the other as explicit searchable legacy history. Do not interleave them
   by timestamp or replay old user commands as new work. Missing/corrupt source
   metadata fails migration without replacing the current pointer.
5. Validate artifacts, tool pairs, recall links, and pagination. Atomically
   activate the destination pointer and schema marker; then enable the facade.
   A restart resumes the recorded phase instead of copying a second time.

For the first migration, shared compaction chunks may remain in their original
store behind a read-only alias; preserve source role/revision when resolving
them. New user chunks belong to `sessions/user`; task chunks belong to the task
store. Do not alias new user and Worker writes to a common mutable directory.
`/api/context/attachment?role=backend` remains a legacy resolver for old links;
new user-history links use `role=user`.

Default rollout to the legacy path until migration and both adapters pass their
gates. A staged configuration flag selects the new facade per installation.
Reverting that flag after new turns have been written requires a validated
export/checkpoint of those turns and artifact references to the previous
effective mode's store. Reopening only the pre-migration backup would discard
new conversation history. Preserve the new store and disable new admission if
export fails. Runtime rollback to the previous engine is separate from this
storage/version rollback. Keep new schema fields additive until rollback support
has shipped.

## 13. Implementation sequence

Each row is a separately reviewable change. Phases 1–6 gate default rollout;
phase 7 is independent follow-on work. Do not move files and change behavior in
the same first extraction.

| Phase | Concrete changes | Exit gate |
| --- | --- | --- |
| 1. Contracts and facade | Add `internal/useragent` contracts/controller with injected ports. Adapt existing HTTP chat and semantic events behind a disabled rollout flag; retain legacy behavior. | Existing chat, cancellation, history, and voice tests pass with the flag off; fake-engine contract tests cover admission and one terminal outcome. |
| 2. Shared user context | Introduce the conversation-store port over `contextmanager`; separate model identity from conversation identity; add restartable migration and legacy recall/artifact adapters. | Classic and Realtime projections read the same migrated conversation; clear/compaction/pagination and migration failure/restart tests pass. |
| 3. Independent Worker lifetime | Lift task-manager construction to daemon startup; extract execution sessions from shared runtime services; give foreground and tasks separate gates/contexts. Keep one Worker lane and compatibility tools. | Both modes create/query/update/cancel tasks; switching does not stop work; no duplicated device/monitor services or shared transcript writes. |
| 4. Engine adapters and switch | Extract Realtime policy behind the controller, then wrap Classic VAD/turn/STT/LLM/TTS; restrict Classic foreground tools. Connect both to the same sinks and switch transaction. | Cross-mode conversation, text/audio routes, provider cancel behavior, stale output, config failure rollback, and task handoff pass parity tests. |
| 5. Unified events | Adapt task reports, handoffs, and monitor notifications into the durable inbox. Add Notice/Confirm card projection and capability negotiation. Replace old acknowledgement ownership one producer at a time. | Class-specific delivery, muted/interrupted playback, stale confirmation, duplicate events, switch/restart recovery, and no duplicate old/new dispatch pass. |
| 6. Default and cleanup | Enable the new facade after parity and migration validation. Remove mode-specific HTTP/history routing and obsolete notification ownership; retain documented rollback support. | End-to-end acceptance below passes; operator docs describe effective behavior and migration. |
| 7. Optional Worker/Timer extensions | Add resource-aware parallel dispatch, recap producers, and versioned schedule-context migration. | Compatibility matrix, blocked-GUI fairness, memory revision protection, occurrence dedupe, and board resource limits pass before increasing concurrency. |

Proposed package boundaries:

```text
internal/useragent/                  # controller, contracts, turns, switch
internal/useragent/engine/realtime/  # provider adapter; imports realtimevoice
internal/useragent/engine/classic/   # pipeline adapter; injected execution port
internal/useragent/inbox/            # domain events, claims, delivery receipts
internal/agenttask/                  # evolve existing manager and task contracts
internal/agent/                     # existing services + execution/store adapters
internal/stream/                    # existing semantic/media contracts
cmd/daemon/                        # composition, config application, shutdown
```

Keep `internal/useragent` independent of `internal/agent`; neutral DTOs and ports
flow inward. `internal/agent` may implement these ports. Compose adapters in the
daemon to avoid a circular dependency. Package names can settle during the
first extraction; ownership and dependency direction are the required contract.

## 14. Validation and acceptance

Extend existing tests around `classic_voice`, `config_lifecycle`,
`realtime_busy`, `realtime_response_watchdog`, `realtime_turn_policy`,
`realtime_semantic`, `realtimevoice`, `agenttask`, context persistence, and
history reconciliation. Add new tests for behavioral invariants rather than
copies of interface declarations or source-text checks.

| Scenario | Required result |
| --- | --- |
| Realtime conversation → Classic → Realtime | Same conversation and recent facts/tool outcomes; no re-execution of restored task creation. |
| Main-model/provider change | User conversation survives; incompatible provider-private state is excluded and replay is budgeted. |
| GUI task runs while mode changes | Same task ID, goal revision, context, and device ownership; its result reaches the new engine once in context. |
| Confirmation outstanding during switch | Card and token survive; one valid response resumes the same task; old tokens fail. |
| Old provider emits after switch/cancel | No stale text/audio/tool execution; already confirmed Worker effects remain reportable. |
| Candidate engine cannot open/replay | Previous configuration and conversation remain effective; failed recovery is visible and retryable. |
| Notice interrupted, muted, or process restarts | No false heard acknowledgement; pending delivery survives and duplicate context is suppressed. |
| Classic text-only on a PC without voice helpers | Typed chat and Workers work; no microphone, speaker, VAD, or Smart Turn initialization. |
| Unsupported image or saturated media queue | Explicit capability/capacity failure; no silent text conversion or corrupted audio turn. |
| Migrate both legacy roots with attachments and chunks | Deterministic source selection, valid recall/preview links, restartable activation, recoverable old data. |
| Roll back after new conversations have been written | Export preserves new turns and artifact links; failure leaves the new store intact and stops new admission. |
| Clear history during a pending report/confirmation | Old claims cannot acknowledge a new context; tasks survive unless explicitly cancelled. |
| Worker parallelism enabled later | Matrix and device leases are enforced through every tool entry point; blocked GUI work does not stall eligible classes. |

Run `make check` from the repository root after implementation/documentation
changes, using the pinned Docker environment. CI runs the full validation
profile. Run `make check-full` locally only when explicitly requested or when
investigating a full-suite failure. Use manifest-listed focused suites for
iteration. Provider protocol mocks cannot prove deployed service interruption
or replay behavior; schedule a separate live validation before enabling each
provider, without placing API calls or device flashing in this design task.

Record conversation/engine/output epochs, request/turn/task/event IDs, queue
latency, first text/audio latency, switch duration/failure phase, stale-output
drops, inbox age, delivery attempts, and Worker resource wait reasons. Keep
diagnostics free of raw audio, credentials, and private tool results. Compare
latency and peak memory to the legacy path on RV1106 before default rollout;
retain one Worker lane until measured headroom supports more.

The refactor is ready to become the default when both engines pass the same
contract tests, user history remains continuous across switches, background work
and confirmations survive those switches, and each event class satisfies its
specified delivery rule. Product decisions about recap cadence, proactive
wakeup policy, video, and provider cache keepalive can then proceed independently.
