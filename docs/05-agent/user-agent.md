# User Agent

The daemon has one User Agent with three engines. `input_mode = "stt"` selects
Classic, `input_mode = "realtime"` selects Realtime and `input_mode = "skydive"`
selects Skydive. All three use `sessions/user/` for the displayed conversation. Classic runs
with the main model and the complete runtime-filtered agent tool catalog.
Realtime delegates work to the same Worker manager regardless of provider.
Skydive handles conversation and device input directly, without Workers.

## Skydive

In Config Web, select **GPT Subscription** as the main model provider and
sign in with a paid ChatGPT account. Then select **Voice → Skydive → Apply**.
Skydive uses that record's OAuth login, not its model ID, an API key or a
Realtime provider. A missing or ineligible login stops the connection rather
than switching engines. ChatGPT determines access and quota.

Typing in chat starts a text session without opening the microphone or
sharing the screen. Starting voice from the board or browser sends microphone
audio and **the entire connected screen** to ChatGPT over WebRTC and enables
**direct device control**. You can also type instructions during voice.
End the session to stop sharing and control. Video uses the board
Frame Service's H.264 stream; the environment bridge does not supply this
stream. If capture fails, voice continues without video.

The [Skydive protocol](https://github.com/colonelpanic8/freefall/blob/main/docs/protocol.md)
is undocumented by the provider. Aico displays `text1` ink replies as chat
messages. Voice sessions play only audio returned by Skydive. If the service
returns text alone, the reply stays in chat and is not read aloud.

Skydive sends taps, cursor moves,
drags, scrolls, key chords and focused text directly to the configured HID
or ADB input provider. ADBKeyboard or a reachable Phone Bridge clipboard is
needed for non-ASCII text. Modifier holds apply to subsequent key presses;
ordinary keys cannot be held down.

Input requires a recent video frame with a detected active area. Dark borders
can hide the true screen edge. Skydive clamps rounded pointer coordinates up
to 32 pixels beyond the left or right edge and 48 pixels beyond the top or
bottom edge to the nearest active pixel. Relative moves start from the
adjusted position. If either axis exceeds its tolerance, the point is rejected.
Unsupported commands, requests for confirmation and input while another task
owns the device also fail rather than being retried. Skydive
reports the result of dispatch to the service; the next video frames show the
effect. The Agent log records each action's sequence, type, result, failure
category and elapsed time without recording key values or typed text.
Successful idle waits appear only at debug level.

For pointer actions, inspect `[agent][skydive] action` in
`/userdata/agent/log/agent.log`. Each entry identifies the frame used for
input, its active rectangle and orientation, and the cursor before the action.
`x_mode` and `y_mode` distinguish absolute pixels, relative offsets and omitted
axes (`cursor`). `raw_x` and `raw_y` are numeric requests; `pixel_x` and
`pixel_y` are the resolved, rounded frame coordinates. Valid points also show
`normalized_x` and `normalized_y` on the device's 0–1000 scale. Drag origins
use the `from_` prefix.

`overflow_x` and `overflow_y` measure the distance beyond the detected edge
in pixels: negative means left or above, positive means right or below.
For accepted points, `clamped_x` or `clamped_y` shows the adjusted coordinate
on each affected axis. For `invalid_coordinates`, check `x_error` and `y_error`.
`out_of_bounds` means the tolerance was exceeded. `malformed` means the axis
could not be decoded; the raw payload is omitted. A skipped command (`prior_failure`) has no
frame or resolved point. Compare it with the first failure in the batch.

Existing Workers can finish independently, but Skydive does not consume
their queued reports.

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

The controller keeps each engine's tool access separate.
Classic keeps the pre-refactor backend agent surface: each run resolves the
complete runtime-filtered catalog, including device control, shell, search,
MCP, memory, scheduling, and configuration tools that are available on the
current platform. This catalog is resolved by `Runtime.runTools()` so hardware
and bridge changes are reflected at the next run.

All Realtime providers share the [client delegation router](realtime-voice.md).
It checks local phone commands before calling the helper model. GPT-Live
(including `openai/gpt-live-*` on OpenRouter), Qwen Live and Moss Live use
native events with no foreground tools. Gemini, xAI, Volcengine, Speko, StepFun
and OpenRouter GA models receive only the `delegate` function.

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
including observation and subsequent actions. A Worker that needs the user's
help ends its run and releases the device. Classic tries to acquire the same permission on
its first `device-cli` command and holds it until the turn finishes. If a Worker
already holds it, the command returns `device_busy` with the owner's `task_id`
and does not access the device. Conversation and non-device tools can continue.

## Existing task and delivery contracts

Only Classic exposes `create_agent_task`,
`update_agent_task`, `query_agent_task`, and `cancel_agent_task`.
Classic executes ordinary requests directly and only
creates a task for work that should continue outside the current turn, such as
an explicitly requested background lookup. Realtime delegates
ordinary device work and lookups as well. In either mode, acceptance is not
completion. A Worker can report progress without stopping. If it needs
[help from the user](human-handoff.md), it explains what to do in its final answer.

[GPT-Live, Qwen Live and Moss Live](realtime-voice.md) use client delegation.
All three receive progress through `session.thinking.append`
and final results through `session.commentary.append`.

If `query_agent_task`, `cancel_agent_task`, or `update_agent_task` cannot find
the supplied `task_id`, the error includes a `tasks` array of candidate IDs,
statuses, and short prompts. Query and cancel list outstanding work, including
results awaiting delivery. Update lists only tasks that can still take a new
goal. The list is empty when no candidates remain. Omitting `task_id` on a
query still requests the normal outstanding-work report.

The EventQueue carries both Worker progress and final results. It keeps only
the latest pending `task.progress` per running task in memory and persists
Worker and scheduled outcomes in `realtime-events.json`. Native Live sends
progress to the active delegation. Gemini, xAI, Speko, StepFun and OpenRouter
GA models receive it as silent session context when idle. Progress never enters result batches,
Classic speech, or standby phone notifications. Live commentary sessions push one event
at a time and settle it on a successful write. Other Realtime sessions keep
their batching and playback rules. Classic records notices and broadcasts them to chat during an active
voice session or after a foreground turn. When a TTS provider and a playback
route are configured, Classic also plays the first sentences of each result
and treats a result as
delivered only after it played. A result that was cut off or failed to play
stays in the queue and is tried again after a delay; an ordinary result that
fails three times counts as delivered. Without a speaker the notice is the delivery. Classic
does not open a voice session for this. Results that arrive while a voice
session is listening are told inside that session, and the user can speak
over them: the words decide, as in Realtime, whether a result is told again,
only asked about, or dropped. Results that finish close together are told in
one telling.

In standby, the daemon tries a local `notification_send` through Phone Bridge
without opening the app or starting a conversation. When Classic cannot speak,
a successful app reply settles a result. When Classic can speak, the notification does not
replace playback: the result stays queued until it has been spoken. If no
route is available or delivery fails, the event waits in the queue. An
in-flight attempt is stopped and checked before the session takes over. It
uses the same queue. There is no second inbox or delivery ledger.

Scheduled work resumes from its recorded conversation anchor. A `gui`
schedule holds device permission throughout the run; a `background` schedule
runs without device access. Context copies are installed only after the
complete copy is durable.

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
