---
sidebar_position: 17
---

# Realtime Voice Module

Realtime voice is the Agent's full-duplex audio path for
`input_mode = "realtime"`. The daemon keeps the microphone and speaker open
for one live session, while the selected provider performs turn detection,
speech generation, transcription, and (when supported) tool calls.

This page describes the repository implementation. Provider wire details are
documented separately in the [Qwen Live API reference](https://help.aliyun.com/zh/model-studio/qwen-audio-live-api-reference);
the adapter package must not be treated as an OpenAI-compatible wire protocol.

## Responsibilities and boundaries

### Input transcription

Realtime audio understanding and user-facing transcription are separate
outputs of the same provider session. The provider consumes microphone audio
directly to produce a response. The client uses the final user transcript for
Web history and local phone shortcuts without sending a second text prompt.

GPT-Live, OpenRouter, Qwen, xAI, Gemini, Volcengine, and StepFun use their provider-native transcription paths (some OpenRouter alpha routes omit caller transcripts; see the table below). The
ordinary `[stt]` configuration applies only to `input_mode = "stt"` and does
not configure a realtime session. The configured Agent locale controls the
realtime response language through the session instructions; it does not set
or restrict the provider's input transcription language.

The realtime path is split into three layers:

```text
daemon/realtime_wakeup.go
  session lifecycle, audio capture/playback, history, task updates,
  notifications, tool execution, and chat bridge
              │
              ▼
internal/agent/realtimevoice
  provider registry, normalized events, optional capabilities,
  device/provider media negotiation, and managed resampling
              │
              ▼
  Native: qwen.go, openai.go, openrouter.go, xai.go, gemini.go, moss.go, volcengine.go, stepfun.go
  Broker: speko.go → mint credential, then delegate to Gemini Live or xAI
```

`realtimevoice.Provider` and `Session` expose only semantics the daemon needs:
PCM upload, normalized events, session information, and close/error streams.
Authentication, endpoint construction, JSON framing, event names, and native
audio formats stay inside each adapter.

`ProviderRegistry` maps a provider name to a factory. `ProviderRegistry.Open`
then wraps the raw session in a managed session that:

- negotiates the device-facing input and output `AudioFormat`;
- resamples mono PCM16 when the device and provider rates differ;
- forwards normalized events without exposing provider JSON;
- refreshes the output resampler when Gemini announces a runtime rate; and
- reports optional capabilities from the actual session implementation.

The `Conversation` wrapper keeps optional operations explicit. Callers must
feature-detect these interfaces instead of assuming every provider supports
them:

| Capability | Purpose |
| --- | --- |
| `KeepAliveSender` | Maintain an idle connection without requesting a response |
| `TurnCommitter` | Send a client-side end-of-turn marker when the provider requires it |
| `ResponseInterrupter` | Cancel/truncate a response during barge-in |
| `VideoSender` | Stream H.264 screen video on a negotiated send-only track, independently of tool images |
| `ToolResultSender` | Return a tool result on the live connection |
| `NotificationSender` | Speak prepared text directly, without starting a text conversation |
| `TextSession` | Inject text and explicitly request a response |
| `NotificationSession` | Request a spoken system reminder or task update independently of typed chat |
| `CommentarySender` | Share user-facing progress or results without forcing a reply |
| `ContextReplayer` | Restore recent user context after reconnecting |

## Shipped adapters

| Adapter | Transport | Notes |
| --- | --- | --- |
| Qwen Live | JSON WebSocket | 16 kHz PCM16 in, 24 kHz PCM16 out; duplex conversation, input and output transcripts, typed messages and client delegation. History is supplied in the instructions. |
| OpenAI GPT-Live | JSON WebSocket or WebRTC | Defaults to 24 kHz mono PCM16 both ways. `gpt-live-1.2` optionally uses WebRTC for Opus audio and H.264 screen video. Both support captions, typed input, startup text history and client delegation. |
| xAI | JSON WebSocket | xAI realtime event aliases are normalized to the shared event model |
| Volcengine | JSON WebSocket | [Doubao Seed Realtime 1.0](https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md) (`1.3.0.0`); 20 ms frames of 16 kHz PCM16 in, 24 kHz PCM16 out. Supports paired conversation replay, Worker delegation and spoken notifications. No typed prompts or video frames. |
| Gemini | Gemini Live WebSocket | `setup`/`serverContent` protocol; input/output transcription and function responses; server VAD does not expose Aico speech boundary events |
| Speko S2S | HTTP mint + delegated provider WebSocket | Mints a short-lived provider credential, then uses the selected Gemini or xAI adapter; OpenAI/WebRTC routing is intentionally rejected |
| Moss | JSON + binary WebSocket | [MOSS-Live 1.1](https://platform.moss.cn/docs/reference/moss-live) (`moss-live-1.0` compatibility ID); 16 kHz PCM uplink / 48 kHz PCM downlink; immediate playback chunk acknowledgements and client delegation. Voice input only (no `/api/chat` text injection, configurable `voice`, or camera/screen frames). |
| StepFun | JSON WebSocket | [StepAudio 3 Realtime](https://platform.stepfun.com/docs/zh/api-reference/realtime/chat) (`stepaudio-3-realtime`); 24 kHz PCM16 both ways; server VAD, nested function tools, and `delegate` routing. Tool results require an explicit `response.create`. Modalities stay `text` plus `audio`; text-only sessions are rejected. No native Live delegation events. |
| OpenRouter Realtime | JSON WebSocket | OpenRouter Realtime Alpha (`wss://openrouter.ai/api/alpha/realtime?model=<author>/<slug>`); 24 kHz mono PCM16 both ways. Dispatches by `model`: **OpenAI Realtime GA** event schema with `delegate` tool for conversational S2S models (`openai/gpt-realtime-2.1` default with `gpt-transcribe` caller transcription and automatic fallback when rejected upstream, `openai/gpt-realtime-2.1-mini`, `x-ai/grok-voice`, `elevenlabs/realtime-v1-*`, `qwen/qwen3.8-omni-flash-realtime`, `qwen/qwen-audio-3.1-realtime-*`, `google/gemini-*-live` / `google/gemini-live-1` with transcripts, no manual cancellation in alpha, and automatic tool continuation, `microsoft/realtime-flash-1` / `microsoft/azure-realtime`, `fish-audio/realtime-1-mini`), or **GPT-Live** native WebSocket for `openai/gpt-live-1` and `openai/gpt-live-1.2` (native client delegation, `openrouter-events` session metadata/cost events, no WebRTC screen video). Dedicated STT/TTS and deferred single-shot models are rejected. |

Speko is a control-plane adapter, not another PCM relay. Its lease wrapper
emits `ErrSessionRotated` before expiry so the daemon can reconnect and replay
the persisted realtime context.

## Event and history lifecycle

Each connection starts with the same bounded [conversation snapshot](foreground-background-agents.md).
The adapter chooses how to carry recent text and private reference data without
requesting a response:

- GPT-Live on the native `openai` adapter seeds `session.input` with recent
  dialogue only; older transcripts, timing and work data go into the
  instructions, not the delegation transcript. On OpenRouter,
  every model receives startup history in its instructions, because upstreams
  differ in the history items they accept and how fast.
- Qwen Live and MOSS Live receive quoted history blocks in `session.update`
  instructions. MOSS omits blocks that would exceed its 16,000-character limit
  rather than truncating the base instructions.
- Gemini, xAI and StepFun replay text and a separate
  reference after connecting. Speko uses the same upstream replay, never the
  broker's credential request.
- Volcengine replays complete pairs. If the dialogue contains unpaired messages,
  it sends the dialogue as reference text to avoid losing interrupted turns.

The daemon consumes provider-neutral `Event` values. A typical audio turn is:

```text
audio → speech_started → speech_stopped → input_committed → transcript_final
      → response_started → transcript_delta/audio/tool_call
      → response_done or response_cancelled
```

Providers may omit or reorder parts of this sequence. Gemini, for example,
does not emit Aico speech boundary events, so the daemon uses a local energy
gate only to prevent background task updates from entering while the user is
speaking. It does not replace Gemini's server-side turn detector.

For replies without a chat request or provider response ID, the daemon assigns
a local response ID so conversation history can group and save transcript
deltas even without a final transcript. Chat completion fills in a missing
reply only if the stream recorded no assistant segment for that request.
If Gemini sends more transcript text after `turnComplete`, the Web history
and the saved user context both update the same completed reply. The daemon
groups late chunks into a session revision, preserving the reply's timestamp
and usage. It saves pending text before the next turn or session shutdown.
Late text from an interrupted reply is dropped until new input or a model
turn starts the next reply.

User final transcripts are appended to the realtime user context as soon as
they arrive. Assistant text/transcripts are persisted only for a completed,
non-suppressed response. Tool calls are executed by the background-capable
realtime tool executor; tool results are sent back through
`ToolResultSender`, and providers that require explicit continuation receive a
new `CreateResponse` after all results for that response have arrived. If another
reply is running, already requested, or owed to the user's speech by then, the
result is sent without a continuation: an accepted task announces its own
outcome later. Only a failed call still gets a continuation, after that reply,
unless the next reply already had the failure in its context.

All Realtime providers use client delegation. GPT-Live (including
`openai/gpt-live-*` on OpenRouter), Qwen Live and Moss Live emit native events
without tools. Gemini, xAI, Volcengine, Speko, StepFun and OpenRouter GA models
expose **one function**, `delegate(objective, context?)`. Both arguments are strings.
The daemon converts the call into a delegation using the provider call ID.
The client routes both forms through the same ordered queue.
A provider cancelling a function call withdraws only pending routing, never
a Worker already dispatched.

All realtime audio providers share the same local rules for Simplified
Chinese, Traditional Chinese, English and mixed speech. The reply language
does not affect matching. A confirmed final user transcript can start a
single phone action before the provider delegates.

Qwen and GPT-Live send incremental captions without a confirmed end of
speech. The adapter groups captions on the first reply caption or after
a 900 ms gap for Web history and turn matching. Partial, synthesized and
disconnect-flushed transcripts cannot trigger actions. The router checks
the local rules when a delegation arrives. Typed chat, screen-dependent
actions and multi-step goals also require a delegation.

During a spoken tap or long press, the client can start one plain read-only
screenshot while captions arrive. App launches, navigation and ordinary
conversation skip this capture. A new utterance, a conflicting clause or a
canceled conversation discards the preview before any UI Grounding runs. Only
a matching visual delegation within six seconds grounds and sends the preview
to the helper. The Worker still checks a fresh frame before input.

The first matching request owns the action. A later native delegation for
the same command can receive the running Worker's result. A matching
`delegate` call receives its normal acknowledgement. Neither starts another
Worker. Duplex providers associate captions by audio turn. Where that ID
is unavailable, the client pairs a matching command once within five seconds.
A fresh utterance can repeat the same command.

An unmatched transcript never calls the helper on its own. For a new
delegation that is not a supplement, the router checks the objective against
the same rules. A match starts a GUI task and skips the helper request and
the Worker's first planning turn. While the phone is busy, only a complete
command that does not depend on the current page waits in the queue and then
runs directly: opening an app, going home or opening a system panel. Back and
swipes refer to the page the user saw, so they join the current task and the
Worker looks at the screen before acting.

Local shortcuts cover system navigation, system panels, single swipes and
app launches. Chinese phrases such as "向下滑" and "往下滑" ask for content
further down. They describe finger travel only when the caller names the
finger, and the Worker follows the same rule. For `open_app`, it matches the complete app name against built-in
aliases or a unique available name from the current Phone Bridge inventory.
The client does not enumerate installed apps. Unknown names require planning.
If a delegated goal starts with a clear app launch, the Worker can launch
the app while retrieving relevant memories, then check the screen and
continue with the remaining steps.

Background lookups can run alongside independent phone operations. The
helper sees background tasks for corrections and cancellations. For a
self-contained phone command, the GUI Worker receives only the current
objective. The router preserves explicit dependencies on earlier work.

Pending handoffs can outlive a conversation. Both transcript and delegation
routing check the pending questions and option labels. While a choice or an
approval is pending, possible answers go to the helper to continue or dismiss
the original task. Unrelated shortcuts can run locally and leave the handoff
pending. A phone command never answers a request for the user to operate the
phone, such as restoring the picture or signing in, so shortcuts still work.

Live models are asked to preserve short commands verbatim. For matching and
deduplication, the router can ignore a recognized verification or reporting
clause that the provider appends to a single action. Any direction or target
in that clause must agree with the action. The router keeps the caller's
own instructions intact, and the Worker still verifies the result. When a
finished command agrees with the summary, the caller's words are used.

A caller caption received within the last two seconds can veto a local or helper step if a
provider summary changes the target or drops part of the request. Questions,
alternatives and compound actions require normal planning, except for a safe
initial app launch. A delegation can proceed before the final transcript.
If the transcript confirmed next is a complete local command matching the pending
delegation, the client cancels a helper request still in progress and runs the
command, as it does when the transcript arrives first. If the confirmed transcript
contradicts a captionless pending delegation from the same turn, the router
re-evaluates with the caller's caption. New speech never settles an earlier
delegation.
For a single tap or long press, the router can treat a leading Chinese
description of the current screen as context. It checks the full request
for safety constraints before using the gesture.

For other requests the [helper model](configuration.md#model_settingsmodel)
chooses the actions, targets and Worker kind. It defaults to the main model and
automatically disables or minimizes reasoning effort during delegation routing
to reduce first-action latency.
The optional fixed-choice decision model has no delegation role. If the
helper times out, a self-contained single phone action becomes an ordinary
GUI task with the original objective, unless a choice or approval is
pending. For an
independent GUI request the helper can include one optional `operation` in
its create action. The client validates the operation and builds the device
command locally. Corrections, cancellations and supplements use ordinary
routing. Known negations, alternatives, repeated inputs and sensitive actions
such as submitting a payment are excluded from direct input.

For a tap or long press, the router can send a **phone screenshot to the helper**
even when the voice provider receives no video. The screenshot includes
numbered boxes when
[UI Grounding](ui-grounding.md) is available and enabled. The helper selects
the visible target by its actual box ID or by a point in the 0–1000 coordinate
range. A list position does not identify a box. If capture is unavailable or
the helper rejects the image, routing continues with text within the same
timeout. Missing or invalid operations leave the full task with the Worker.

The Worker owns the device during input. Before a tap or long press it checks
the device, screenshot geometry, layout and target region against a fresh
frame. A changed target or a routed observation older than 15 seconds triggers
fresh inspection and normal planning. A goal change discards the proposed
input. A launch confirmed by Phone Bridge or system search completes without
another model call. After a single navigation or swipe gesture, the board
checks locally for a screen change for up to 1.5 seconds. It does not call
the model or hold the phone when there is no picture. If no change is seen,
the task still ends and says that the effect is unconfirmed. Visual taps and
unconfirmed launches still require model verification. After a single
non-launch input, the Worker can only observe the screen with `look` and `wait`. App launches retain the
full recovery path, including system search.

On iOS with keyboard isolation, the Worker reserves exclusive HID access
before checking a planned step. A direct bridge launch or pointer gesture
can run without a USB profile switch. The keyboard attaches on demand for
text input.

A delegation can cancel several tasks before creating or revising one goal.
The helper returns an ordered `actions` array. The daemon validates the
whole plan against the candidate list. The task manager checks live state
and queue capacity under one lock before applying changes.
An unknown, duplicate or finished target rejects
the batch. Only the surviving goal owns the delegation's progress and result
channel. Independent new goals require separate delegations.

If the helper returns a single update after its GUI target completed normally,
the daemon checks the latest independent command against the local rules.
For example, “go back” can run once if the phone is now idle. The daemon
uses the original request, skips a second helper call and logs
`delegation_guard reason=completed_gui_step`. This recovery excludes
supplements, handoffs and conflicting or partial transcripts.

For each new or revised goal, the helper specifies the stopping condition
and reporting requirements in `task`. Explicit counts take precedence.
The Worker can reuse recorded findings to avoid repeating observations.

The helper supplies only the added work for a new device goal. If a GUI
task is running or queued, the manager appends the goal to that task
and preserves its history, ID and any explicit ordering constraints.
A correction updates the complete goal in place if the Worker kind stays
the same. A change of kind requires cancellation and a new task. A bound
provider supplement can only update the original task within its kind.
Explicitly cancelled tasks cannot receive additions.
If the previous task finished during routing, the new goal starts on its own.
Background lookups, standalone Aico speaker volume requests and work that needs
only phone data the user connected in the Aico App run independently of GUI work. The helper defaults volume requests to Aico's
speaker unless the user or context indicates another target. Phone, app
and call volume requests use GUI work. When nothing should change,
the helper can return `{"actions":[]}`. Live sends
no failure commentary and function calls receive `{"status":"noop"}`.
Missing or null `actions` is still an invalid response.

During device voice sessions, the board can play a short local cue if a
`delegate` function call is still pending after 350 ms and the provider has
yet to speak. The cue indicates receipt only. Look for `delegation_cue queued=true`
in `agent.log`. The function response reports the actual routing decision.
For an app launch, navigation or swipe that can run at once, the client waits
up to three seconds and returns the outcome as
`{"status":"finished","result":"..."}` instead of announcing it separately.
Every provider that uses function calls then knows the current state. Actions
that are queued, time out, need model verification or fail return `accepted`
first, and their results are reported as usual.

Once the foreground is idle, Gemini, xAI, Speko, StepFun and OpenRouter GA
models receive the latest pending milestone for each running task through
`SendText()` alone.
This updates the current session without requesting a reply, sending another
function response or adding progress to replayable history. While the user
or model is speaking, a newer milestone replaces the pending one. A goal
change, cancellation or final result withdraws it. Final results still use
`SendText()` followed by `CreateResponse()`. Volcengine supports direct
speech only and receives final results without intermediate progress.

Following the [GPT-Live prompting guide](https://developers.openai.com/api/docs/guides/live-prompting),
the voice prompt uses the configured language (English or Simplified Chinese)
with the headings `Backchannel policy`, `Interruption policy` and `Delegation policy`.
An interruption stops speech, not ongoing work. A pause is time to listen,
not a reason to repeat a question. Only video sessions answer screen questions
from a clear current view; other sessions delegate inspection. Only function-based
adapters receive `delegate` calling instructions. Saved preferences reach the
voice model without backend-only memory tool instructions.

The shared Live instructions describe the connected device and require
delegation even for a single action such as opening an app. A transcript
alone never ends the session. For Moss, check `agent.log` for
`Moss Live session.delegation.created` to distinguish a request received
by the adapter from a spoken reply without a delegation.

Look for `delegation_route` in `agent.log`. The `route` field identifies a
local match (`local`), a validated helper operation (`helper_step`) or
ordinary routing (`helper`). It records the selection before Worker checks.
For transcript shortcuts, look for `route=local reason=transcript` and the
task ID. A matching provider echo logs `delegation_guard reason=transcript_echo`.
A later transcript that completes routing logs `transcript_settled`, and a
timeout that becomes an ordinary task logs `helper_timeout`.
`helper_request` records the duration and error of a helper request, and
`direct_step` records whether the effect of a single action was confirmed.
For delegated requests, the event includes the delegation ID, candidate count, elapsed routing time
(`helper_ms`, including any screenshot capture), action names and routing
outcome (`applied`, `noop`, `ignored` or `failed`). The `reason` field
distinguishes provider errors, timeouts, empty or truncated replies,
malformed JSON, invalid schemas, invalid plans and task manager rejections.
These events omit conversation text, task goals and raw model responses.
Look for `delegation_preview reused=true` and `age_ms` to verify preview reuse.
Check `delegation_guard` for a conflicting caption (`caption_mismatch`),
a changed device or backend (`phone_changed`, `platform_changed`, `tools_changed`)
or a failed screen check (`visual_unverified`). The Worker logs
`delegation_step fallback=look` when it discards a planned input and inspects the screen.
A failed submission says nothing about the outcome of earlier work;
the Worker reports its own result separately.

All Realtime providers delegate a request to end the current conversation
separately from task work. Only a new delegation routed to
`end_conversation` can trigger this [return to standby](foreground-background-agents.md#ending-a-conversation).
It requires no farewell, creates no Worker and does not cancel existing work.
Without this delegation, the session stays open even after a spoken farewell.

By default, GPT-Live sends `session.start` on the [primary WebSocket](https://developers.openai.com/api/reference/resources/live/primary-websocket/)
and waits for `session.started`. Recent user and assistant messages go in
`session.input` at startup on the native `openai` adapter (or in `session.start`
instructions on OpenRouter, which also negotiates `openrouter-events`), never as
new requests. Typed messages use
`session.thinking.append` with a null delegation ID and a request to reply
aloud. Text chat displays the reply transcript and still uses Live audio.

With `screen_video = true` on a native `openai` `gpt-live-1.2` record, voice sessions use
[Live WebRTC](https://developers.openai.com/api/docs/guides/voice-webrtc?api=live).
The Agent posts the session configuration and SDP offer together to
`POST /v1/live/sessions`, negotiating bidirectional Opus audio and send-only
H.264 video. The `oai-events` data channel carries captions, delegations and
reports; the Agent does not send `session.start` again. Only after
`session.started` does it subscribe to the board's hardware-encoded
`frame_service` stream (5 fps, target 2 Mbit/s). The model can answer questions
about clearly visible content directly. Device actions still require delegation.
If capture fails, audio continues and the Agent tells the model to disregard
old frames and delegate screen inspection. The subscription closes before
session teardown or reconnect.

GPT-Live and Skydive reserve space for browser microphone audio captured while
WebRTC connects (up to 10 seconds). They send up to three 20 ms packets per
tick until caught up. The regular queue then keeps at most 160 ms of audio.
Capture bursts replace the oldest samples rather than blocking speaker playback.
Muting the microphone clears queued WebRTC audio. At session
close, the Agent logs the peak microphone queue depth and discarded duration,
plus inbound audio RTP packet count, loss and jitter when available. Compare
these to distinguish local backlog from network issues.

OpenAI's [client delegation](https://developers.openai.com/api/docs/guides/live-delegation)
contains an ID, target and timeline offset, not the request. The adapter allows
300 ms for late captions without blocking audio, then passes fresh caller input
and recent conversation to the router. For task requests the backend decides
whether to create, revise or cancel work. An interruption alone never cancels work.
Each delegation closes its audio interval even if no transcript arrived.
Later captions from that interval are context only, not a new objective.
Typed input uses its own sequence, independent of audio offsets.

Qwen requests `delegation: {"type":"client"}` in `session.update` and waits for
`session.updated` before streaming. Moss uses `attach_session` and checks
`session_attached.data.delegation`.
For `session.delegation.created`, the router reads the objective, recent
conversation, and editable goals. It can stop selected tasks, create a Worker
or update one with a complete replacement goal. For `session.delegation.cancelled`
(also accepted as `session.delegation.cancel`), it selects outstanding work to
stop. The daemon rejects invalid targets rather than guessing. Decisions run
in order without blocking audio. A correction keeps the Worker ID and replaces
the delegation ID; a late cancellation of the old ID cannot stop the new goal.
Duplicate cancellations are ignored during routing. If routing fails, the
Worker remains bound and a new cancellation can retry. A request withdrawn
before a Worker was assigned never starts work.

Speaking over a reply stops playback without cancelling delegated work.

Workers keep screenshots in their own execution context. The voice model
receives a report, not the Worker's tool results. The snapshot excludes
historical tool calls and tool output, device state, screenshots, audio, video
and delegation IDs. It does not affect live screen sharing.

Seed Realtime keeps ASR separate from playback control. `response.created`
opens playback; `response.canceled` immediately clears queued audio, while
`response.done` lets it drain. Parallel tool results are returned together
in `conversation.item.create`, in call order. The server resumes automatically.

Seed uses the same delivery queues as other realtime providers. Instead of
asking the model to read a prompt, the Agent sends `speech_text_buffer.commit`
with the notification text or a short spoken Worker report. Seed adds the
speech to its live context. The Agent saves the spoken task report in local
chat history, but excludes private voice notifications. For direct synthesis
(`chat_tts_text`), `response.output_audio.done` can be the last event until
the session closes. Delivery still waits for local playback to drain.

Qwen Live sends separate transcript streams, without explicit response boundaries.
The adapter uses caption timestamps and quiet gaps to group local replies.
Silent duplex audio does not start a reply or hold one open. When transcription
lags, the Web UI places earlier speech above its reply without moving a later
interruption above it. The adapter never commits audio or requests a response.
Typed messages use `session.item.create`. For `qwen-audio-3.1-live`, the client
deduplicates requests by `event_id` because supplements reuse the original
`delegation_id`.

With `qwen-audio-4-live`, the client ignores a repeated
[operation](https://www.alibabacloud.com/help/en/model-studio/qwen-audio-live-server-events#session-delegation-created)
if either `event_id` or `delegation_id` has already been accepted on this connection.
A `session.delegation.update` revises, resumes or replaces only the task named
by `target_delegation_id`, even when that task is waiting for user input.
The new ID takes over its progress and result.

A `session.delegation.get` requires a `target_delegation_ids` array. Only an
explicit `[]` queries all tasks in the session. A pending handoff still reports
`waiting_for_user` after the completed task leaves the task history.
A `session.delegation.cancel` must specify either one `target_delegation_id`
or at least two distinct IDs in `target_delegation_ids`. The adapter ignores
malformed target fields.
Each valid query or cancellation receives one `session.commentary.append`
on its own ID. The shared two-second wait includes retries to record a
queued task's cancellation. The reply includes `error` if any stop remains
unconfirmed at the deadline or a target could not be stopped.

Duplex inference needs a running input audio clock, even during a typed
conversation. As in the [Qwen Audio Agent integration](https://qwenaudio.github.io/qwen-audio-agent/zh/voice-frontends/qwen-audio-live),
the adapter sends 100 ms of zero PCM at a time when capture is absent or stalls.
It does not open a microphone for text chat.

To diagnose missing speech, match the `event_id` of `session.commentary.append`
to the `client_event_id` of `session.commentary.appended` in `agent.log`.
A receipt means Qwen accepted the result, not that it spoke. Compare the
receipt's `start_ms` with subsequent `Qwen Live output transcript` entries
on the session timeline.

To investigate Qwen Live throttling, check the Agent log on the device.
Timestamps are UTC.

```sh
grep -E 'qwen_live_(upgrade_error|error|usage|closed)|session ended:' /userdata/agent/log/agent.log | tail -30
```

`qwen_live_upgrade_error` records the HTTP status and any retry or rate
limit headers on a rejected WebSocket upgrade. For an established connection,
match `qwen_live_error` to the original `session ended` message. Check
`error_code`, `error_param`, `error_metric` and `error_limit` when supplied.
Use the session, request and event IDs to correlate the incident with
Model Studio. A generic `Throttling` response alone cannot identify the limit.

The first usage snapshot and at most one per minute thereafter appear as
`qwen_live_usage`. Errors and `qwen_live_closed` also include the latest
cumulative usage and its age, when available. `usage_*_tokens` appears only
when supplied by the provider. `context_usage_ratio` measures context occupancy
and has its own sample age, `context_age_ms`. The `_60s` fields cover the current
connection in one-second buckets. Audio duration includes input clock fill
and quiet output frames before playback filtering. `sent_text_tokens_est_60s`
estimates only text items, progress and commentary sent to the provider.
`instructions_tokens_est` covers the initial instructions separately.
Check account-wide RPM, TPM and concurrency in Model Studio at the same time.

Speech and tool or background-task execution can overlap in one response, so
the realtime instructions require an outcome-claim gate: before a result showing
the actual outcome is available, the model may only acknowledge that it is
handling the request; it must report success or failure from that evidence
afterward. A tool result that only says work was accepted, queued, or started
does not count. A tool error does count as failure to start or update the work,
so the model must report that instead of continuing to say it is handling the
request. An accepted `delegate` call is only an acknowledgement; the final
task update supplies the outcome. Cancellation
is separate: `cancelling` means the stop is still in progress, and only
`cancelled` confirms that the work stopped; that status is not a success or
failure of the original work. Unrelated requests must start their own task
instead of folding into existing work.

Live sessions that implement `CommentarySender` handle their own announcements.
The daemon pushes each queued result separately via `session.commentary.append`,
even during speech, without batching, a follow-up `response.create`, or a
playback check. A successful transport write settles that event. A failed
write leaves it and subsequent events pending. The same push rule applies to
reminders. The server decides what to say and when; silence or an interruption
does not cause the daemon to repeat the update or claim the next response.

Reports for a current delegation carry its `delegation_id`. Reminders and
results from earlier sessions are session-level commentary. GPT-Live requires
an explicit `delegation_id: null` for session context. It limits each append
to 500 tokens; the adapter splits long text at UTF-8 boundaries using a
conservative 500-byte limit. GPT-Live, Qwen Live and
Moss Live use `session.thinking.append` for quiet `<progress>` updates and
`session.commentary.append` for results and reminders. Moss Live limits each
message to 2,000 Unicode characters.

GPT-Live also accepts [multiple updates for one client delegation](https://developers.openai.com/api/docs/guides/live-delegation#receive-a-client-delegation).
Each Worker `<commentary>` sends the enclosed text via `session.commentary.append`
with the same `delegation_id` and a fresh `event_id` per append. This does not
close the delegation or settle its final result. A request for help is a final answer.

Other providers wait for an idle session. Text providers send a private item
followed by a response request. Their notification responses are private
speech: playback must drain before acknowledgement, and the notification
does not enter user-visible history.

On the board, a final audio chunk makes the playback session read-only while
it drains. The Agent skips keep-alives for that session and opens a new one
for the next reply without ending the voice conversation.

For providers without commentary, a spoken task update counts as delivered after the
response that tells it completes and its playback drains. A chat sent while it
is still playing waits for it to finish. A response that fails, is muted, or
does not finish playing returns the update to the queue, marked so the model
tells it again. While the speaker is muted, updates wait and are told once it
is unmuted. An update whose response fails or does not finish playing three
times counts as delivered, so a fault cannot repeat it for the whole session.
When the user speaks over a result:

- If none of the result has played yet, it is returned to the queue and told
  in full after the user is answered.
- Otherwise the daemon records a private note about the interruption. It sends
  this silent note only to providers with text input. The user's words then decide what happens to the
  result (decision op `interrupted_report`, see
  [Configuration](configuration.md)): if they want it, it is told again briefly
  once they are answered; if they do not, it is dropped; if that is unclear,
  the model only asks whether they want to hear it. Each time the same result
  is spoken over again, it steps down once more, from telling to asking to
  dropping, and unclear words step it down one step further, so a result the
  user keeps speaking over does not keep coming back.

The board cannot tell how much of an interrupted result the user heard: it
only sees when audio was sent, and voice clients play from their own buffer.

## Audio routes and the Web UI voice mode

A realtime session takes its audio from a `RealtimeAudioIO` endpoint
(`src/agent/internal/agent/realtime_voice.go`): a recording backend for the
microphone and a playback backend for the reply, in the formats negotiated with
the provider. The conversation, tools, transcripts, and history are the same
for every endpoint; only the audio path differs.

| Route | Started by | Microphone and speaker |
| --- | --- | --- |
| `device` | Wake word or double-tap on the device button | Board audio through `audio_service` (or the local host backend) |
| `web` | The voice button in the Web UI | The browser that pressed it, over `/api/realtime/voice/ws` |
| `text` | A `/api/chat` message while no conversation is running | None; the provider is asked for text replies |

The Web UI shows the same voice mode for the `device` and `web` routes: an orb
above the composer, microphone and speaker mute buttons, and an end button.
Text typed in the composer is injected into the live session only if the
provider supports text input. Only the tab that started a `web` session captures and
plays audio; other tabs, and every tab during a `device` session, only display
it.

A `text` session is not voice mode. It opens no microphone or speaker, the
Web UI does not show the orb, and `GET /api/realtime/voice` reports `idle`.
Its replies stream back to the chat request as text. Background task results
that finish during the session are delivered as text in it; spoken voice
notifications stay pending for a voice session or the standalone speech path.

One conversation runs at a time. A wake word or double-tap during a `device`
or `web` conversation is ignored, so it cannot open the board microphone when a
`web` conversation ends. A wake word, double-tap, or Web UI voice start
during a `text` session ends that session and opens the requested voice route
instead; the conversation history carries over. When the provider caps a
session's lifetime, the daemon reconnects and the conversation continues on the
same route with its mute state.

While a GUI Worker is running, the daemon keeps the current connection open.
After 30 seconds without microphone audio or a completed response, it checks
between turns whether the adapter needs idle input. This does not open a
microphone for text chat or add a user message. Queued tasks and background
Workers alone do not trigger keepalives.

- [Gemini Live](https://ai.google.dev/gemini-api/docs/live-api/session-management#inactivity-timeout)
  ignores WebSocket Ping/Pong for its 120-second client inactivity limit. The
  adapter sends 100 ms of silent PCM instead. Audio input charges can apply.
  xAI, StepFun and non-duplex Qwen also use uncommitted silence at their native
  sample rates. Speko follows the upstream adapter.
- [Moss Live](https://platform.moss.cn/docs/reference/moss-live) uses its `ping`
  event. [GPT-Live](https://developers.openai.com/api/docs/guides/live-conversations)
  and [duplex Qwen](https://help.aliyun.com/zh/model-studio/qwen-audio-live-go-sdk)
  already maintain their audio clocks. [Seed](https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md)
  signals mute and unmute when capture stops and resumes.

If the provider still closes an idle session during GUI work, the daemon
reconnects unless the user stopped the conversation. Audio can be interrupted
while reconnecting. Unsent chats carry over; a sent request is reported as
interrupted, never automatically repeated. Live delegation IDs are valid only
on their original connection. Running tasks wait for a new binding to send
progress. If a task finishes without one, GPT-Live receives queued commentary
and then the result as session-wide updates.

If only the local microphone detected speech and the provider never confirms
that turn, the 60-second watchdog releases the pending input instead of ending
the conversation during GUI work. Actual requests and responses still time out
if they stall.

Classic (`input_mode = "stt"`) sessions use the same Web UI voice mode and
endpoints, with the `device` and `web` routes only; see
[Web UI voice mode](audio-features.md#web-ui-voice-mode) for how a Classic
session behaves on each route.

The Web UI uses these endpoints:

- `GET /api/realtime/voice` returns `available` (the realtime or Classic
  continuous voice loop is running), `state` (`idle`, `connecting`, or `active`), `route`, `muted`,
  `speaker_muted`, and `https_port` (the Agent's HTTPS port while it is
  serving, used to reopen a plain HTTP page where the microphone is allowed).
  A conversation that was asked to stop reports `idle` at once, while the
  daemon is still closing it.
- `POST /api/realtime/voice/stop` ends a `device` or `web` session and returns
  the daemon to standby. It does not end a `text` session.
- `POST /api/realtime/voice/mute` takes `{"muted": bool}`,
  `{"speaker_muted": bool}`, or both. A muted microphone sends silence, so the
  provider keeps receiving a continuous stream and its turn detection sees
  silence instead of a stall. A muted speaker plays silence in place of the
  reply and drops speech already queued for playback; transcripts, tools, and
  history continue. A notification that would be spoken while the speaker is
  muted stays pending.
- `GET /api/realtime/voice/ws` starts a `web` session. Binary frames carry
  signed 16-bit little-endian PCM in both directions. The agent sends JSON
  control messages: `capture_start` and `playback_start` carry the PCM format,
  `capture_stop` ends microphone capture, `playback_stop` drops queued speech
  after a barge-in, and `ended` carries the reason the session ended. Closing
  the socket ends the session. The endpoint rejects a start while another
  voice session is connecting or active; a running `text` session is ended
  so the voice session can start.

The daemon never waits on the browser: reply audio is queued and written to
the socket in the background. A browser that falls about 40 seconds of speech
behind is disconnected, and the session ends. The Agent log records why a
browser voice socket closed.

Browser echo cancellation is not guaranteed to remove speech played through
Web Audio, so use headphones if the reply interrupts itself. A failed `web`
session reports its error in the Web UI and does not play the device failure
announcement.

### HTTPS for browser audio

Browsers expose the microphone only to a secure context, which means HTTPS or
`localhost`. The board's web services therefore listen on both HTTP and HTTPS:

| Service | HTTP | HTTPS |
| --- | --- | --- |
| Config Web | `http://192.168.42.1` (80) | `https://192.168.42.1` (443) |
| Agent Web UI | `http://192.168.42.1:8080` | `https://192.168.42.1:8443` |

The same ports apply on the board's Wi-Fi address. The HTTP ports stay for
compatibility. Each HTTPS port follows the same LAN access rules as its HTTP
port, and requests over the USB link are trusted on both. The Agent enables
HTTPS with `-https-addr`, and Config Web with `--https-port` and `--tls-dir`;
the shipped systemd units set them.

The board has no public DNS name, so it cannot use a publicly trusted
certificate. Instead the board keeps a local certificate authority in
`/userdata/agent/tls/` (`ca.pem` and the private `ca-key.pem`), shared by both
services. Whichever service starts first creates it. Each service issues a
certificate for the address a client connects to, such as `192.168.42.1`, a
Wi-Fi address, or `localhost`, and stores it under `certs/` so it stays the
same across restarts until shortly before it expires. The authority is
name-constrained to loopback, private, and link-local addresses and to
`localhost`, so trusting it cannot make a browser accept a certificate for a
public site. It is kept in user data so it survives firmware updates.

To use browser voice:

1. Open `https://192.168.42.1:8443` (or the board's Wi-Fi address on port
   8443). Pressing the voice button on a plain HTTP page opens this address
   automatically; over Wi-Fi the browser may ask for the device password
   again there, because it treats the HTTPS page as a different site.
2. Accept the browser's certificate warning for this address. Installing the
   authority is not required: the page is still a secure context after the
   warning is accepted. Each address is a separate site, so USB and Wi-Fi
   addresses each need their own confirmation, and some browsers ask again
   after some time.
3. Optionally, install the authority as a trusted root to remove the warning
   on that device. Download it from `/tls/ca.pem` over the USB link, for
   example `http://192.168.42.1/tls/ca.pem`. The download is refused over
   Wi-Fi, even after signing in: installing a root is a trust decision, and a
   plain-HTTP response on the local network could have been replaced. On
   macOS, open the file in Keychain Access and set it to Always Trust. Firefox
   keeps its own certificate store, so import it there as well.

Certificate validity follows the board's clock. The firmware sets a default
system time close to the real time, so certificates issued before the clock
is synchronized are still accepted by browsers.

To replace the authority, delete `/userdata/agent/tls/` and restart both
`aico-agent` and `aico-config-web`; restarting only one leaves the two
services on different authorities. Browsers that trusted the old authority
then show the warning again.

## Configuration

Use `[voice_settings.mode].input_mode = "realtime"` and select a named provider record:

```toml
[voice_settings.mode]
input_mode = "realtime"

[voice_settings.realtime.providers.qwen-main]
type = "qwen"
api_key = "$DASHSCOPE_API_KEY"
workspace_id = "ws-example"
model = "qwen-audio-4-live"
voice = "zhixia"

[voice_settings.realtime]
provider = "qwen-main"
```

If you omit `model`, Qwen Live uses `qwen-audio-4-live`. To keep the previous
default, set `model = "qwen-audio-4.0-realtime-preview"`.

Provider-specific credentials and routing fields belong under
`[voice_settings.realtime.providers.<name>]`; `[voice_settings.realtime]` selects
the record. The provider handles turn detection. See the
[Agent Configuration Reference](configuration.md#voice_settingsrealtime) for all fields
and provider visibility rules.

## Testing and extension points

Provider translators and wire framing have focused tests under
`src/agent/internal/agent/realtimevoice`. Managed-session tests cover media
conversion, event forwarding, and capability detection. Daemon tests cover
configuration, event-loop admission, playback, and notification behavior.

To add a provider:

1. Implement `Provider.Open` and a raw `Session` in `realtimevoice`.
2. Normalize native events into `Event` values and keep native payload types
   private to the adapter.
3. Implement only the optional capability interfaces the provider actually
   supports.
4. Register the factory in `DefaultProviderRegistry` and add its descriptor to
   the shared provider metadata.
5. Add protocol replay tests before enabling the provider in Config Web.

The old `rtclient` package was the Qwen/OpenAI-specific transport seam. It is
no longer a runtime dependency; new code belongs in `realtimevoice`, with
provider-specific protocol behavior kept in the corresponding adapter.
