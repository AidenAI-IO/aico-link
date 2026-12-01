---
sidebar_position: 7
---

# Agent Context Lifecycle

This document gives the end-to-end view of what enters an Aico Agent run, where each context layer comes from, and when it is refreshed. It complements [Session Memory Compaction](session-memory.md), which focuses on conversation-window compression, and [Memory Plane](memory-plane.md), which focuses on device, long-term, and task-episode memory.

## Context Layers

Each run is assembled from several layers. Some layers are persisted memory, while others are request-local prompt context.

| Layer | Source | Visibility | Persistence |
| --- | --- | --- | --- |
| Base instruction | built-in Agent instruction plus `agent.toml` `prompt` | Agent | configuration |
| Runtime defaults | built-in prompt rules, host runtime information | Agent | not persisted |
| Turn state | state message before each user turn: device type, `controller_time`, `controller_timezone`, `shared_files`, screenshot | Agent | conversation history |
| Skills | skill index plus active `SKILL.md` content | Agent | skill files and skill state |
| Runtime context | `RunRequest.RuntimeContext`, for example phone bridge state | Agent | not persisted |
| Tool catalog | resolved built-in tools plus skill tools | Agent can call | not persisted in memory |
| Session summary and user profile | session and long-term profile files | Agent system prompt; the user profile also ends the realtime instructions | filesystem memory |
| Recalled device memory | `recall_device_memory` tool results | Agent tool context | filesystem memory |
| Conversation history | hot-window memory, optional compressed-history markers | Agent | filesystem memory |
| Input attachments | `RunRequest.Attachments` | Agent user messages | current run only |

## Agent Execution Loop

The Agent uses a streamlined execution loop that processes user input through tool calls and generates responses directly. All runs share a single iteration budget controlled by `MaxIterations`.

Execution flow:

```text
Run starts
  |
  v
Agent receives user input and context
  |
  v
Agent decides on action (tool call or final answer)
  |
  v
Execute tool calls as needed
  |
  v
Generate final response
  |
  v
Run ends
```

The Agent has access to all registered tools throughout execution and manages its own task breakdown strategy based on the request complexity.

## Prompt Shape

For the current execution loop, `Runtime.Run` builds a `RoleProfile` before execution. The Agent system prompt contains:

1. role identity;
2. base instruction;
3. built-in default behavior;
4. available skills summary;
5. active skill instructions;
6. request-local runtime context, if provided;
7. role rules;
8. available tool information;
9. session summary and long-term profile, if available.

The per-call user message is built from the current loop state, including the original request, conversation history, world state, and any previous tool results.

## Memory Recall

The active session summary and synthesized long-term profile can enter the Agent system prompt. Device Memory content is not injected into every run.

Device Memory content is not injected before execution. The model may call `recall_device_memory` on demand when the task materially depends on saved device or UI knowledge. Runtime does not run a pre-execution relevance router, force a first tool call, or rewrite the model's query; the tool records the IDs it actually returns on the Episode.

Normal Device Memory recall returns only active and applicable records. It is capped at five results and approximately 4,800 output characters. Disputed and legacy conflicted records remain available only to background consolidation.

## Run Lifecycle

At a high level, one run follows this sequence:

```text
RunRequest
  |
  v
normalize input and activate requested skills
  |
  v
resolve model, context window, tools, and memory handle
  |
  v
begin session: detect/rotate boundary and append current user input
  |
  v
start EpisodeRecorder
  |
  v
build role profile and agent memory
  |
  v
agent execution loop
  |
  v
commit session: append assistant output and save snapshot
  |
  v
request session-memory maintenance
  |
  v
commit task Episode and notify background consolidation
```

`CurrentEnvironmentHints` are lightweight facts already known to runtime, such as screenshot size, language, and last observed app name. They must not perform device actions. If fresh screen evidence is needed, the Agent must use tools.

## Update Mechanisms

### Runtime Context

Runtime context is supplied per request and is not written back into memory. The phone bridge is the main producer today. It keeps connection status, platform, heartbeat time, app foreground/background state, return-entry state, PiP Bridge state, and the latest phone environment. Each run receives compact state facts in the `<state>` block: `app_connected`, `app_state`, `app_platform`, `app_pip_enabled`, `app_fgs_enabled`, `app_connected_apps` (the phone data the user connected in the companion app), and `app_time_zone` (the phone's time zone). When the bridge disconnects, stale environment data is cleared, but the last connected apps and phone time zone are kept, because a backgrounded iOS app still serves data commands. The realtime voice model does not receive `<state>`; its session instructions carry the same connected apps and phone time zone, and its session time uses the phone time zone.

Tool availability is evaluated separately from the model-facing runtime-context
text. Before each conversational run, the Agent filters App-only tools and
their supported actions from the same live Phone Bridge and BLE capabilities.
`open_app` remains exposed because it can select BridgeOpenApp or fall back to
SearchLaunchApp. `open_url` remains exposed when its visible-browser fallback
for HTTP(S) URLs is configured. `bridge_clipboard`, `bridge_calendar`,
`bridge_contacts`, and `bridge_notification` are exposed only when foreground
Phone Bridge, Dynamic Island restoration, PiP/FGS polling, iOS BLE Wake, or the
direct BLE notification-query path can execute the relevant operation. In an
iOS BLE Wake-only state, clipboard actions and contacts update are omitted;
contacts query/create and notification send/query are filtered independently.

External runtime signals may add model-facing facts to runtime context without
overriding session-boundary detection. For example, when the physical wakeup
button interrupts an in-flight voice turn, the next voice input receives runtime
context describing that interruption. Session continuation still follows the
normal boundary rules, such as the short-gap continuation rule. A normal wakeup
after the previous turn has finished goes through the same automatic detection.
These signal facts are not persisted as session-event relationship labels.

### Session Hot Window

At run begin, session management detects whether the input starts a new session
and appends the current user input to `memory/session/events.jsonl`. At run
commit, it appends the assistant output, persists the current snapshot with
`SaveSnapshot`, and schedules filesystem maintenance with
`RequestMaintenance`.

The hot window lives in:

```text
memory/session/events.jsonl
```

At prompt time, retained hot-window events are converted into native chat
messages and inserted between the system prompt and the current
task message. Prompt construction does not render them inside a
`Conversation history:` text block and does not add hot-window labels or
boundary markers.

When session-boundary detection classifies a user turn as a new session, the
runtime archives the whole active `memory/session/` directory into
`memory/session_archive/<closed_session_id>/`, recreates an empty
`memory/session/events.jsonl`, and clears the in-memory conversation window.
Archived sessions are preserved as logs only; they are not restored, listed,
switched back into, injected into prompts, or searched by
`recall_session_chunks`.

### Session Compaction

Session compaction is handled by `MemoryManager.maintainFilesystemMemory`. It reads active `events.jsonl`, decides whether compaction is needed, writes compacted chunks, updates active `summary.md`, and replaces `events.jsonl` with the retained hot window.

Compression can be triggered by:

- prompt-token usage relative to the active model context window;
- reserved token headroom;
- configured percentage threshold;
- event count fallback when prompt-token data is unavailable.

The active context window comes from `ModelResolver.Spec()` when available. Unknown models fall back to `memory/extraction.yaml`.

Compaction preserves context by:

- snapping cuts to legal event boundaries;
- keeping adjacent leading `system_event` and `screen_context` events;
- pinning the root user input when needed;
- summarizing split-turn prefixes and injecting a synthetic hot-window event;
- scrubbing screenshot base64 payloads before persistence;
- resetting `lastPromptTokens` to the retained hot-window estimate after compaction.

The compressed artifacts live in:

```text
memory/session/summary.md
memory/session/summary_archive.md
memory/session/chunks/index.yaml
memory/session/chunks/<chunk_id>.jsonl
```

### Long-Term Memory And Profile

Long-term memory stores user preferences, rules, facts, procedures, and manually saved memories under:

```text
memory/long_term/
```

The `save_memory` and `forget_memory` tools update this store. `profile.md` is rebuilt through the long-term memory profile pipeline, with debouncing to avoid repeated rebuilds during bursts of writes.

Within one runtime, memory tools, `MemoryPlane`, and profile rebuilding share a single `LongTermMemoryStore`. Its parsed-Markdown cache has a fixed admission bound so full scans cannot grow memory without limit or continually replace the useful working set. Long-term index version 2 carries `expires_at`, allowing search and profile generation to reject expired entries before reading their Markdown files.

### Device And Episode Memory

The episode recorder captures tool calls, tool results, screenshots, user corrections, and recorded outcome data during the run. `MemoryPlane.CommitEpisode` persists the trace and notifies the shared background `MemoryWorker`; the worker later invokes `EpisodeProcessor` during the common idle window.

Common episode event types:

| Event type | When recorded |
| --- | --- |
| `tool_call` / `tool_result` | Agent tool use during execution |

The main stores are:

```text
memory/device/
memory/episodes/
memory/lifecycle/
```

Success and failure do not gate learning. The worker independently assesses goal completion, then can create or update procedure, navigation, calibration, failure, or fact Device Memory when direct evidence supports it.

Deterministic device and app profiles remain separate from LLM-generated lessons. Automatic Episode learning does not write user profile, preference, or rule entries to Long-Term Memory.

## Conversation History API

The Agent Web UI on port 8080 and the companion App read the displayed
context through `GET /api/history`. Converting and serializing a long context
competes with the running task on the single-core board, so clients read it in
pages.

| Query | Response |
|---|---|
| none | Legacy: the full history as a JSON array, for older clients |
| `limit=N` | The newest `N` messages (default 50, at most 200) |
| `before=I&session_id=S&limit=N` | Up to `N` messages ending at index `I`, for scrolling back |
| `after=I&session_id=S&limit=N` | Messages from index `I` to the end, for incremental refresh |

A paged response is an object:

```json
{"session_id": "…", "total": 120, "start": 70, "end": 120, "has_more": true, "reset": false, "messages": [ … ]}
```

`start`, `end`, and `total` count raw context messages, including hidden ones
such as the system prompt, so they stay valid cursors while `session_id` is
unchanged. Each message's `request_id` is `context-<role>-<index>` with the
same absolute index, so a message keeps one identity across pages. When the
cursor cannot be honored (another `session_id` after a clear or rewrite, an
index past the end, or an `after` refresh more than `limit` messages behind),
the response is the newest page with `reset: true`, and the client replaces
what it holds.

Message `type` is one of `user`, `assistant`, `tool_call`, `tool_result`,
`notice`, `state`, or `proactive`. A `proactive` message is an assistant
message the Agent started on its own, outside any user turn; see
[Proactive Messages](#proactive-messages).

Chat responses (`/api/chat` `done` and `error` events, and
`/api/chat/result`) carry only the latest turn in `history`: the messages from
the last user message on, at most 200. Clients read older messages through
`/api/history`.

## Proactive Messages

The Agent can speak first. `POST /api/proactive` with `{"content": "..."}`
adds the text to the backend conversation as an assistant message marked
`proactive` and then decides how to tell the user:

| Companion App state | `delivery` | What the user sees |
|---|---|---|
| Connected and `active` | `chat` | The message in the chat page |
| Not in the foreground, notification route available | `notification` | A local notification with the message; the chat page shows it when opened |
| No notification route | `deferred` | The message in the chat page the next time it is opened |

The history is the single record: every outcome shows the same message in the
chat page, so nothing is queued separately. The notification route is the one
`notification_send` already uses (foreground WebSocket, PiP or Android
foreground-service queue, or BLE wake on iOS). It never restores the App
through its return entry, because a notification must not pull the user into
the App. If the send fails, `delivery` is `deferred` and `error` says why.

The append waits for a running task to finish, so a proactive message never
lands between a tool call and its result. The model sees an ordinary assistant
message, so a reply from the user continues from it. After the append, the
legacy event stream carries the message and the semantic stream emits
`message.appended`, which tells open chat views to reload history.

Proactive messages are not supported while `input_mode = "realtime"`, because
the live voice session owns the displayed user context; the endpoint returns
`409 Conflict` there.

## Storage Map

```text
/userdata/agent/memory/
|-- session/
|   |-- events.jsonl             # hot window
|   |-- summary.md               # compressed session summary
|   |-- summary_archive.md
|   `-- chunks/
|-- session_archive/             # closed session logs, not active context
|   `-- <closed_session_id>/
|-- long_term/
|   |-- profile.md               # synthesized profile
|   |-- index.yaml
|   `-- memories/
|-- device/
|   |-- profile.yaml
|   |-- apps/
|   |-- procedures/
|   |-- navigation/
|   |-- calibration/
|   `-- failures/
|-- episodes/
|   |-- index.yaml
|   `-- <yyyy>/<episode_id>/
`-- lifecycle/
```

## Invariants

- Runtime context is request-local; do not use it as durable memory.
- Active session summaries are durable within the current session; archived
  session summaries are logs and are not prompt or recall context.
- Hot-window labels or boundary markers are not injected into prompts or
  durable memory.
- The Agent sees retrieved experience memory and manages its own execution strategy.
- Tool results and screenshots are evidence for the current run; reusable lessons are written only after episode commit or explicit memory-tool calls.
- Device actions must be based on current tool observations or screenshots, not on stale remembered state alone.
