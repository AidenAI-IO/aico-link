# Agent Web UI frontend

This package contains the React and Jotai layer for the Agent Web UI served on
port 8080. Vite generates the browser bundle in
`../internal/agent/web_ui/assets/`. Go embeds that directory in the daemon
binary, so the device needs no Node.js runtime.

One React root and Jotai provider own the application chrome, activity layer,
composer, conversation, and shared UI state. Portals preserve the existing layout
slots while avoiding independent React trees. `src/runtime/application.ts` owns
the chat transport, conversation feed, semantic events, and voice runtime for one
page lifetime. Views consume atoms and invoke typed actions; protocol code does
not read or mutate form controls. The application closes streams, cancels
requests and timers, and releases local audio on page exit. A restored browser
back/forward-cache page starts a fresh application lifetime.

`Conversation` renders raw records from `conversationAtom` with stable React keys for
messages, tool groups, and entries. Reasoning, spoken segments, tool details,
attachments, state details, and the image viewer are React components. Stream
completion updates the same elements, preserving expanded rows, focus, and audio
controls. A scroll boundary captures the current position just before React
prepends older messages, including scrolling performed while the fetch was pending.

Pure identity, grouping, Markdown/speech parsing, and text reveal live in
`src/conversation/`. React text nodes render model output without interpreting
raw HTML. The classic chat, voice, bootstrap, compatibility projection, and DOM
renderers have been removed. Transport and rendering tests exercise the same
typed modules as the application.

The request stream reports delivery and failures, while the raw conversation feed
is the only source of displayed assistant records. HTTP recovery never replaces
them with model context or request-completion text. Running requests and pending
steers share atoms with the composer and activity layer. Stopping requires a
second activation within three seconds. A failed cancellation retains the run
and its stream so Stop can be retried. Steer submission and cancellation are
serialized; rejected steers restore an empty draft.

A send that fails before acknowledgment keeps its payload and request ID in a
recovery atom. It restores an empty composer or offers Restore failed message
without replacing newer input. Retrying the same payload reuses that ID and
sends `Idempotency-Key: REQUEST_ID`. The streaming chat endpoint reserves keyed
requests before resolving input and returns `request_already_accepted` when the
raw user record already exists, including after a daemon restart. A concurrent
unacknowledged delivery returns `request_pending`; it can be retried later.
This opt-in header prevents duplicate execution during network recovery.
Before starting a keyed request in either chat runtime, the endpoint waits for
the acceptance record to be synced to the journal. A write failure or timeout
returns an error and prevents execution.
During the current process, a retry with the same key can resume an input whose
acceptance barrier failed before execution. It reuses the published user row.
After execution is admitted, or after restart restores an accepted record, the
key remains rejected to avoid repeating side effects.
Requests without the header retain their existing request-ID reuse behavior.
Recovery drafts are held for the current page lifetime.

`src/voice/` owns browser microphone capture, resampling, WebSocket PCM transport,
and scheduled playback. Vite builds its AudioWorklet as a separate embedded
asset. End immediately stops microphone tracks, metering, and reply playback.
For an active browser session with the speaker enabled, the socket stays open
for the daemon's final PCM cue, using the same playback path as the wakeup cue.
The daemon closes the socket after playback; the browser also closes it on a
stop failure, a new start, page exit, or a five-second timeout.
Microphone permission granted after cancellation is released immediately. Muting
the microphone clears buffered capture, and speaker mute controls a shared gain
node. Remote/device sessions remain available through status polling and typed
mute/stop actions.

The composer owns attachment drafts, file selection, paste handling, and upload
progress in Jotai. Mixed batches preserve successful images and files when
another item fails. Images remain visual inputs; other files upload to the
shared-file API. The draft retains the four-image and sixteen-item limits and
offers sign-in in a separate tab when the upload session expires. Clearing a
draft aborts its in-flight job and ignores late completions. The legacy
attachment script and its fake-DOM harness have been replaced by typed model
and React interaction tests.

Background tasks, live task details, task history, shared files, file previews,
and notifications are React components. Query atoms share requests, stop polling
when their last subscriber unmounts, and invalidate older responses after
mutations. Task and file rows keep stable keys; polling preserves focus, open
timeline steps, and scroll positions. Queue reordering supports dragging and
Alt+ArrowUp/ArrowDown. Task history fetches pages on demand, deduplicates records,
and aborts pending list/detail requests when closed.

**For you** in the chat toolbar opens the proactive feed. The dialog reads
`GET /api/feed` in cursor order and refreshes on `feed.updated`, stream
reconnection, and return to a visible tab. Each page has a four-second timeout.
If a refresh fails, the last complete list stays visible. Closing the dialog
cancels the current read. Like and Dislike keep the card visible. Press the
selected button again to undo. Disliking a discovery cancels its pending
notification. Delete removes the item and its feedback. Clear all retains
recent eligible feedback. Reset feedback removes reactions even on past items
and leaves the list intact. Delete, clear and reset require confirmation.

File previews retain folder navigation and restore focus to the selected entry
on Back. Images, audio, video, and PDFs use object URLs owned by the rendered
preview. HTML retains its relative base URL inside an opaque sandbox with
scripts enabled and no same-origin access. Preview byte limits apply to the
actual response as well as listing metadata. Shared-file links use React hover
cards and open fresh metadata with the last click taking precedence. The old
inspector, task-history, shared-link, and toast scripts have been removed.

Hardware resources are fully rendered by React from `resourcesAtom`. Its first
subscriber starts one polling loop and its last subscriber stops it. Visibility
changes abort pending requests and reset CPU/network sampling. The resource
model and polling tests replace the previous fake-DOM script tests.

The connected-device preview and Core services panel also render from Jotai
atoms. Shared polling owners abort requests on unmount or a hidden tab, reject
late responses, and apply request timeouts without overlapping polls. Only
Phone Bridge status is polled for device details. The black Play card does
not request screenshots or video. Play expands it and mounts the standalone
preview's WebRTC and pointer controllers with frame-synchronized control.
Shrink, Escape, tab hiding, navigation and unmount abort playback, reconnects
and remote input. Returning to the tab requires another Play.

Core services poll only while their panel is expanded. The collapsed summary
retains its last snapshot and update timestamp without keeping the polling owner
mounted; its tooltip explains that updates pause while collapsed. CPU samples
reset across visibility changes, reopening, and process-ID changes. Service rows
and incident controls use stable keys, preserving focus and the selected incident
as new snapshots arrive. Incident logs are unit-scoped, share in-flight requests,
and reload the latest tail when reopened; the UI does not present them as an
archived log for a particular incident. The old `core_services.js` and imperative
device renderer have been removed.

## Diagnostics and styles

Non-conversation reads use shared shimmer placeholders while their first data
is pending, including device previews, resources, services/logs, task details,
files/previews, and diagnostic snapshots. Loading is distinct from a successful
empty response or an actual failure. Refreshes retain existing content and
clear prior errors while retrying. Hardware CPU and network rates show placeholders
until enough samples arrive; individual services use `CPU ...` while sampling.
Placeholders provide accessible status labels and
respect reduced-motion preferences. Chat streaming and activity indicators
retain their existing behavior.

Context, Memory, and the Debug tabs are React views in `src/diagnostics/`.
They use the same provider, theme state, request utilities, TypeScript, lint,
formatting, tests, and embedded bundle as the chat page. Page entry points select
only the requested view; diagnostics do not start chat or voice transports.
The former inline scripts, global handlers, and separate theme/debug scripts
have been removed. Context and Memory share scoped inventory styles. The
workspace stylesheet lives in `public/workspace.css` and is copied by Vite;
diagnostic styles are built into `assets/app.css`.

Snapshot atoms cancel requests when their last view closes and reject late
responses. Context retains its last successful snapshot on failure. Memory
reports partial section failures, keeps filters and expanded cards through a
refresh, and loads episode details on demand. Coordinate capture/upload/action
operations cancel superseded reads; hiding the page or switching tabs cancels
in-flight work and pauses automatic capture. Normalized coordinates map to the
active device touch region for both cropped and full screenshots. Marker
coordinates survive automatic refreshes. UTG filters retain their values while
its snapshot refreshes. Screenshot action requests keep the existing API.

The Microphone tab opens a same-origin WebSocket to
`/api/debug/microphone?mode=processed` or `?mode=raw` only on user request.
The Agent sends `recording` once the board microphone opens. Sending `stop`
or reaching 60 seconds returns one binary WAV; other text reports an error.
This socket disables WebSocket compression so iOS browsers can receive the WAV.
After a manual or automatic stop, the panel waits up to 120 seconds for the
board to finalize and transfer the clip, including up to 75 seconds for the write.
Leaving the tab closes the socket and releases the preview URLs.

## Raw conversation history

The chat view reads `GET /api/conversation` and `/api/conversation/events`.
Both expose the same raw presentation records. The view does not reload model
context to replace a streamed answer. Each record has a stable `id`, timestamp,
and `revision`; completion updates that record in place. Tool prose is recorded
as its own assistant segment before the tool call, and a delivered steer closes
the preceding segment. Late voice transcripts carry `before_id` to place them
above the corresponding reply.
An aborted model response keeps its received text as an interrupted segment;
retry output starts a new segment instead of overwriting the previous text.
Tool calls and results retain `tool_call_id` across the runtime, journal, HTTP,
and SSE paths. The view pairs results by call and request IDs, including
same-name calls that finish out of order. Records from older versions without
call IDs retain their arrival-order pairing.

The HTTP response contains `session_id`, `revision`, `start`, `end`, `total`,
`has_more`, and `messages`. `limit` and `before_id` (the first loaded record ID)
select older pages without skipping late transcripts that insert earlier rows.
A request
with `since=REVISION&session_id=SESSION` returns `changes: true` and the newest
version of each changed record. A changed session or an invalid cursor returns
a fresh page with `reset: true`. The SSE endpoint sends the same records as
`{session_id, revision, message}` updates. Fetch changes on every reconnect;
SSE delivery alone must not advance the HTTP recovery watermark.

The Agent records messages under `CONFIG_DIR/conversation/messages.jsonl`,
independently of the ContextManager. In-memory observation and SSE delivery
remain ordered and do not perform disk I/O. A separate serial writer queues
complete records immediately and checkpoints in-progress text at most once per
second. Failed first appends stay queued and retry before later journal writes;
an in-memory row alone is not treated as a durable journal base. Failed final
appends save the newest revision in an atomic checkpoint, retaining it until
the journal accepts that revision. Checkpoints retain the first revision so
rows without a journal base recover in their original insertion order. If the
first session append also failed, an empty journal can recover one unambiguous
checkpoint generation; multiple generations are reported instead of guessed.
If both writes fail, the pending revision remains in memory for retry. A process
restart restores the latest checkpoint under its original ID and marks the
unfinished message interrupted. Completed checkpoint records remain completed
and are repaired into the journal during recovery. Graceful shutdown drains
pending writes within the server's five-second shutdown deadline and reports
remaining failures; late callbacks get a final write attempt without leaving
retry timers running. A crash can lose queued writes and text since the last
successful checkpoint, including a new row whose journal and checkpoint writes never succeeded.
Each daemon restart rotates `session_id` so clients cannot reuse a cursor from
an in-memory revision that was newer than the recovered checkpoint.
The disk journal and its checkpoints retain their own generation until Clear,
so rotating the client cursor cannot invalidate a checkpoint awaiting repair.
Clear session, clear-all, and handoff reset clear this journal as well as model context.
Compaction and model changes do not rewrite the displayed conversation.
The journal currently loads the retained conversation into memory; HTTP paging
limits client transfers, but does not limit the Agent's retained history.

Recording starts with this version; existing ContextManager history is not
converted into raw records because it cannot recover the original streamed
identities or intermediate content. `/api/history` retains its previous contract
for existing companion App versions. App clients can adopt the new raw API
without coupling their display state to model context. The Context debug page continues to inspect model context explicitly.

## Development

Before running Go commands that compile `internal/agent` directly, prepare
the assets from the repository root. Repeat this step after frontend changes.

```bash
bash scripts/build-agent-webui.sh
```

The default uses the pinned Docker build stage. With a compatible Node.js and
npm installation, pass `--native` to build in a temporary directory. Both paths
replace the generated assets, including hashed audio worklets, without touching
the host's `node_modules`. The firmware, local launcher, container images and
Docker test suites build these assets automatically.

Commit frontend source files and dependency lockfile changes. Git ignores the
generated assets. For frontend development, run `npm ci` and `npm run check`
from this directory to type-check, lint, check formatting, build and run Vitest.
Run `make check` from the repository root to verify the embedded resources
through the Go HTTP handler as well.
