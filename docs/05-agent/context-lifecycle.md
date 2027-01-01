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
| Runtime context | `RunRequest.RuntimeContext`, for example a voice-interruption note | Agent | conversation transcript |
| Tool catalog | resolved built-in tools plus skill tools | Agent can call | not persisted in memory |
| User profile | saved profile, preference, and rule memories in Long-Term Memory | last section of the Agent system prompt; also ends the realtime instructions | filesystem memory |
| Recalled device memory | `recall_device_memory` tool results | Agent tool context | filesystem memory |
| Conversation history | current session transcript, with a compaction summary in place of compacted messages | Agent | session transcript |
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
3. device memory evidence guidance;
4. environment and built-in default behavior;
5. the screen information persistence rule;
6. available skills summary;
7. role rules;
8. response language guidance;
9. the user profile section, if the user has saved profile, preference, or rule memories.

The system prompt is the first message of the session transcript. A prompt setting saved since the last task, such as the locale or time zone, rewrites it at the next run; a changed user profile is written into a new revision of the transcript, so an unchanged profile keeps the provider prompt cache. Tools are sent as tool schemas rather than prompt text, and full skill instructions enter the context through `skill_read` results.

Each model request sends the transcript as native chat messages: the system prompt, earlier turns (or a compaction summary in place of compacted ones), and the current turn's runtime context, `<state>` message, user message, and tool exchanges.

## Memory Recall

The user profile section is the only memory injected into the Agent system prompt. It lists saved profile, preference, and rule memories, bounded to about 1,500 characters; facts and sensitive memories are never listed and are reached with `recall_memory`. There is no session summary in the system prompt: conversation removed by compaction is reached on demand with `recall_session_chunks`.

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
start EpisodeRecorder
  |
  v
build role profile; load or rotate the session transcript and refresh its system prompt
  |
  v
append runtime context, turn state, and user message to the transcript
  |
  v
agent execution loop, pruning and compacting the transcript as needed
  |
  v
commit run: request a debounced user-profile rebuild
  |
  v
commit task Episode and notify background consolidation
```

`CurrentEnvironmentHints` are lightweight facts already known to runtime, such as screenshot size, language, and last observed app name. They must not perform device actions. If fresh screen evidence is needed, the Agent must use tools.

## Update Mechanisms

### Runtime Context

`RunRequest.RuntimeContext` carries request-local facts from the voice path. When present, it is appended to the transcript as an assistant message before the turn's `<state>` message and user message; it is never written to Long-Term or Device Memory. Phone state reaches the model through the `<state>` message instead. The phone bridge keeps connection status, platform, heartbeat time, app foreground/background state, return-entry state, PiP Bridge state, and the latest phone environment. Each run receives compact state facts in the `<state>` block: `app_connected`, `app_state`, `app_platform`, `app_pip_enabled`, `app_fgs_enabled`, `app_connected_apps` (the phone data the user connected in the companion app), and `app_time_zone` (the phone's time zone). When the bridge disconnects, stale environment data is cleared, but the last connected apps and phone time zone are kept, because a backgrounded iOS app still serves data commands. The realtime voice model does not receive `<state>`; its session instructions carry the same connected apps and phone time zone, and its session time uses the phone time zone.

Tool availability is evaluated separately from the model-facing runtime-context
text. Before each conversational run, the Agent filters App-only tools and
their supported actions from the same live Phone Bridge and BLE capabilities.
`open_app` remains exposed because it can select BridgeOpenApp or fall back to
SearchLaunchApp. `open_url` remains exposed when its visible-browser fallback
for HTTP(S) URLs is configured. `bridge_notification` is exposed only when
foreground Phone Bridge, Dynamic Island restoration, PiP/FGS polling, iOS BLE
Wake, or the direct BLE notification-query path can execute the relevant
operation. `bridge_clipboard`, `bridge_calendar`, `bridge_contacts`,
`bridge_location`, and `bridge_health` stay registered but are removed from the
model's tool catalog on every run; the model reaches them through
`device-cli app ...` commands (see [device-cli](device-cli.md)).

External runtime signals add model-facing facts this way. For example, when
the physical wakeup button interrupts an in-flight voice turn, the next voice
input receives runtime context describing that interruption.

### Session Transcript

The conversation is one append-only transcript per session. The backend Agent
keeps its sessions in `sessions/backend/` under the config directory, and the
realtime voice conversation keeps its own in `sessions/user/`:

```text
sessions/backend/.current_session        # ID of the live session
sessions/backend/<session_id>.jsonl      # transcript, one message per line
sessions/backend/<session_id>.meta.json  # parent session and token usage
sessions/backend/<session_id>/           # attachments/ and tool-results/
```

Each run appends its runtime context, `<state>` message, user message, tool
exchanges, and assistant output to the live transcript as they happen, and each
append is synced to disk. Prompt construction sends these messages as native
chat messages; it does not render them inside a `Conversation history:` text
block and does not add boundary markers.

There is no session-boundary detection: every run continues the live
transcript. A session rotates only when the transcript is rewritten or reset:

- compaction, pruning, or a user-profile change writes the rewritten message
  list as a new revision whose `.meta.json` names the parent session;
- a model or provider change starts a new conversation at the next task
  boundary;
- clearing the history removes the session files and starts an empty session.

Activating a session records its ID in `.current_session`. Earlier transcripts
stay on disk, but they are not loaded into prompts.

### Session Compaction

Compaction runs inside the execution loop, against the model's usable input
budget, rather than as maintenance after a run. Before each model request the
Agent first prunes stale `<state>` snapshots and older tool exchanges
(`context_prune_threshold`, `context_prune_state_limit`). When the context
reaches `context_compaction_threshold`, the compactor keeps the first two and
the last three messages (extended to cover the whole current turn and complete
tool-call pairs) and replaces the middle with one LLM summary message. See
[Configuration](configuration.md#grouped-runtime-fields) for the thresholds.

The Agent retries a blank or truncated summary up to twice. It requests
more output space only when the model hits its output limit. If the initial
prompt cannot fit, the Agent tries the shorter prompt first. Shortening
affects only historical tool arguments and results in the summary prompt.
Tool errors, results that must remain complete, and existing placeholders
are preserved. The original messages remain available for archiving.

If the summary still fails these checks, cannot fit, or would not reduce
the context, the Agent keeps the current history while the request fits
the usable input budget. It skips further threshold summaries for that run.
Retries never replay GUI actions. Local pruning, the hard input limit and
provider overflow recovery still apply. See [Session Memory Compaction](session-memory.md#compaction)
for the summary budget.

The active context window comes from `ModelResolver.Spec()` when available.
Unknown models fall back to `context_window` in `memory/extraction.yaml`.

The compacted messages are written as a chunk:

```text
sessions/backend/chunks/index.yaml
sessions/backend/chunks/<chunk_id>.jsonl
```

The index records each chunk's session, summary, tags, and entities, which
`recall_session_chunks` searches across all sessions. A chunk that fails to
persist is not recallable; see
[Session Memory](session-memory.md#session-chunks) for the failure cases.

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
/userdata/agent/
|-- sessions/
|   |-- backend/
|   |   |-- .current_session     # live session ID
|   |   |-- <session_id>.jsonl   # transcript
|   |   |-- <session_id>.meta.json
|   |   |-- <session_id>/        # attachments and tool results
|   |   `-- chunks/              # compacted messages and index.yaml
|   `-- user/                    # realtime voice conversation
`-- memory/
    |-- long_term/
    |   |-- profile.md           # synthesized profile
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

- Runtime context belongs to the request and its transcript; do not use it as
  durable memory.
- Rewriting the transcript starts a new session revision; earlier transcripts
  are kept on disk but are never loaded into prompts.
- Compacted messages are recalled on demand through `recall_session_chunks`;
  no session summary or boundary marker is injected into the system prompt.
- The Agent sees retrieved experience memory and manages its own execution strategy.
- Tool results and screenshots are evidence for the current run; reusable lessons are written only after episode commit or explicit memory-tool calls.
- Device actions must be based on current tool observations or screenshots, not on stale remembered state alone.
