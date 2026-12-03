# Agent Web UI frontend

This package contains the React and Jotai layer for the Agent Web UI served on
port 8080. Vite writes the checked-in browser bundle to
`../internal/agent/web_ui/assets/app.js`; the Go Agent embeds that directory in
its binary.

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
second activation within three seconds; rejected steers restore an empty draft.

`src/voice/` owns browser microphone capture, resampling, WebSocket PCM transport,
and scheduled playback. Vite builds its AudioWorklet as a separate embedded
asset. Ending a session stops tracks, playback, metering, timers, and sockets;
microphone permission granted after cancellation is released immediately. Muting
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
late responses, and apply request timeouts without overlapping polls. React owns
the device screen's object URL and releases it when the frame changes or the
view unmounts. A transient failed screen poll retains the last frame with a
stale label; three consecutive failures clear it. Status failures similarly
retain device facts briefly with an unavailable label. An explicit disconnect
clears the screen immediately and rejects concurrent screen responses.
Device enlargement is shared state and still supports Escape.

Core services poll only while their panel is expanded. The collapsed summary
retains its last snapshot and update timestamp without keeping the polling owner
mounted; its tooltip explains that updates pause while collapsed. CPU samples
reset across visibility changes, reopening, and process-ID changes. Service rows
and incident controls use stable keys, preserving focus and the selected incident
as new snapshots arrive. Incident logs are unit-scoped, share in-flight requests,
and reload the latest tail when reopened; the UI does not present them as an
archived log for a particular incident. The old `core_services.js` and imperative
device renderer have been removed.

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
independently of the ContextManager. Complete records persist immediately;
in-progress text uses atomic checkpoints at most once per second. A process
restart restores the latest checkpoint under its original ID and marks the
unfinished message interrupted. A crash can lose text since that checkpoint.
Each daemon restart rotates `session_id` so clients cannot reuse a cursor from
an in-memory revision that was newer than the recovered checkpoint.
Clear session and clear-all reset this journal as well as model context.
Compaction and model changes do not rewrite the displayed conversation.
The journal currently loads the retained conversation into memory; HTTP paging
limits client transfers, but does not limit the Agent's retained history.

Recording starts with this version; existing ContextManager history is not
converted into raw records because it cannot recover the original streamed
identities or intermediate content. `/api/history` retains its previous contract
for existing companion App versions. App clients can adopt the new raw API
without coupling their display state to model context. The context and memory
debug pages continue to inspect model context explicitly.

## Development

Use the pinned Node.js toolchain from the repository test image:

```bash
npm ci
npm run check
```

`npm run check` runs TypeScript, ESLint, Prettier, Vitest, and the production
build. Commit source changes, `package-lock.json`, and the generated
`assets/app.js` together. The repository-level required check remains
`make check` from the repository root.

The Docker web suite copies this package to a temporary directory and verifies
that its regenerated embedded artifacts match the committed files. It does not
replace the host's platform-specific `node_modules`.
