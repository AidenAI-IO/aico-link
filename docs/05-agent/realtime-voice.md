---
sidebar_position: 17
---

# Realtime Voice Module

Realtime voice is the Agent's full-duplex audio path for
`input_mode = "realtime"`. The daemon keeps the microphone and speaker open
for one live session, while the selected provider performs turn detection,
speech generation, transcription, and (when supported) tool calls.

This page describes the repository implementation. Provider wire details are
documented separately in the [Qwen Realtime API reference](qwen-realtime/websocket-api.md);
the adapter package must not be treated as an OpenAI-compatible wire protocol.

## Responsibilities and boundaries

### Input transcription

Realtime audio understanding and user-facing transcription are separate
outputs of the same provider session. The provider consumes microphone audio
directly to produce a response; the final user transcript is used for Web
history and is not sent back as a second text prompt.

OpenAI requests `gpt-4o-mini-transcribe` in both GA and legacy session payloads.
Qwen, xAI, Gemini, and Volcengine use their provider-native transcription paths. The
ordinary `[stt]` configuration applies only to `input_mode = "stt"` and does
not configure a realtime session. The configured Agent locale controls the
realtime response language through the session instructions; it does not set
or restrict the provider's input transcription language.

OpenAI diagnostics record the requested and acknowledged transcription model,
speech start/stop, audio commit, final transcript or transcription failure,
response ID, and tool call IDs. These events may be omitted or reordered by a
provider, so diagnostics do not change response admission or commit a
server-VAD buffer a second time. Final transcript text is user data and must be
handled accordingly.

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
  Native: qwen.go, openai.go, xai.go, gemini.go, moss.go, volcengine.go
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
| `TurnCommitter` | Send a client-side end-of-turn marker when the provider requires it |
| `ResponseInterrupter` | Cancel/truncate a response during barge-in |
| `ToolResultSender` | Return a tool result on the live connection |
| `NotificationSender` | Speak prepared text directly, without starting a text conversation |
| `TextSession` | Inject text and explicitly request a response |
| `NotificationSession` | Request a spoken system reminder or task update independently of typed chat |
| `CommentarySender` | Share user-facing progress or results without forcing a reply |
| `ContextReplayer` | Restore recent user context after reconnecting |

## Shipped adapters

| Adapter | Transport | Notes |
| --- | --- | --- |
| Qwen | JSON WebSocket | DashScope realtime protocol; server VAD/smart-turn, audio transcription, tools, and response cancellation |
| OpenAI | JSON WebSocket | Native OpenAI Realtime events; input transcription is enabled explicitly and response interruption includes truncation |
| xAI | JSON WebSocket | xAI realtime event aliases are normalized to the shared event model |
| Volcengine | JSON WebSocket | [Doubao Seed Realtime 1.0](https://docs.volcengine.com/docs/zh/doubao-voice/seedrealtime.md) (`1.3.0.0`); 20 ms frames of 16 kHz PCM16 in, 24 kHz PCM16 out. Supports paired conversation replay, Worker delegation and spoken notifications. No typed prompts or video frames. |
| Gemini | Gemini Live WebSocket | `setup`/`serverContent` protocol; input/output transcription and function responses; server VAD does not expose Aico speech boundary events |
| Speko S2S | HTTP mint + delegated provider WebSocket | Mints a short-lived provider credential, then uses the selected Gemini or xAI adapter; OpenAI/WebRTC routing is intentionally rejected |
| Moss | JSON + binary WebSocket | MOSS-Live 1.1 (`moss-live-1.0` compatibility ID); 16 kHz PCM uplink / 48 kHz PCM downlink; immediate playback chunk acks. Both tool modes register up to 128 [custom tools](https://platform.moss.cn/docs/reference/moss-live) through `session.update` without enabling Moss's separate delegation protocol. Reserved names such as `web_search` use an `aico_` alias. Sync calls keep the run open until `conversation.item.created` acknowledges each `function_call_output` and the adapter sends `response.create` with the call IDs. `response.done` is a call summary, not a terminal event. Voice input only (no `/api/chat` text injection, configurable `voice`, or camera/screen frames yet). |

Speko is a control-plane adapter, not another PCM relay. Its lease wrapper
emits `ErrSessionRotated` before expiry so the daemon can reconnect and replay
the persisted realtime context.

## Event and history lifecycle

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

User final transcripts are appended to the realtime user context as soon as
they arrive. Assistant text/transcripts are persisted only for a completed,
non-suppressed response. Tool calls are executed by the background-capable
realtime tool executor; tool results are sent back through
`ToolResultSender`, and providers that require explicit continuation receive a
new `CreateResponse` after all results for that response have arrived.

With Moss Live, speaking over a reply stops playback but does not cancel tools
already running, such as `shell`. The daemon sends late results with the
original `call_id` and updates the original tool in chat. It does not restart
the interrupted reply or request a spoken announcement. Explicit tool
cancellation, the tool timeout, and session shutdown still stop execution.

A tool that returns a visual observation, such as `screenshot` or a
post-action screenshot, never sends its image to the model or the user context
as base64 text. The realtime user context stores it the way the backend loop
does: a tool result without the image, followed by a `state` message with the
image as an attachment and its caption (screenshot size, screen-change notes,
UI grounding). What the provider receives depends on the model:

- Models that accept images in the conversation receive the backend tool
  result with the captioned image. The list is kept in
  `realtimevoice.SupportsImageInput`; it holds the `gpt-realtime` family
  (OpenAI Realtime) and `gemini-3.8-live` models. OpenAI receives the image as
  an `input_image` user message after the `function_call_output`; Gemini
  receives it as `inlineData` parts of the function response, with the caption
  in the response.
- Other models, including the default Gemini 3.1 Flash Live, Qwen, xAI,
  MOSS Live, and Seed Realtime, receive the caption wrapped in `<state>` in the tool result and an
  `[Image omitted: ...]` placeholder in place of the image. Their protocols
  take images only as streamed video frames or input buffers, or not at all.

Context replay after a reconnect restores each `state` message into its tool
result. A model that accepts images gets the latest image again; earlier
images, and every image for other models, are replaced by the placeholder.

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

For `qwen3.8-omni-flash-realtime`, the adapter replays historical tool calls
and results as assistant text. DashScope's documented `function_call_output`
flow uses the call ID generated by the model in the active session. The model
rejects results for tool calls inserted during replay, even after acknowledging
the inserted item. Live tool calls continue to use the documented protocol.

Speech and tool or background-task execution can overlap in one response, so
the realtime instructions require an outcome-claim gate: before a result showing
the actual outcome is available, the model may only acknowledge that it is
handling the request; it must report success or failure from that evidence
afterward. A tool result that only says work was accepted, queued, or started
does not count. A tool error does count as failure to start or update the work,
so the model must report that instead of continuing to say it is handling the
request. In backend mode the successful `create_agent_task` result is only an
acknowledgement, so outcomes of accepted work come from a task update or
`query_agent_task` result whose status is `completed` or `failed`. Cancellation
is separate: `cancelling` means the stop is still in progress, and only
`cancelled` confirms that the work stopped; that status is not a success or
failure of the original work. Unrelated requests must start their own task
instead of folding into existing work. Direct-tool mode
(`use_backend_agent = false`) applies the gate to runtime tools such as
`open_app` until they return.

Task updates and voice notifications are injected only when the session is
idle. Notification responses are private speech responses: they are played
through the speaker and acknowledged only after playback drains, but they are
not added to user-visible conversation history.

Text providers send a private item followed by a response request. Moss Live
uses `session.commentary.append` for reminders and task reports, without
`delegation_id` or a follow-up `response.create`. Each batch contains up to
2,000 Unicode characters of user-facing text with one status: `completed`,
`failed`, or `in_progress` for a request awaiting user action.
`session.commentary.appended` confirms acceptance, not playback. If no reply
starts within 15 seconds or the user speaks first, the update remains pending
until the next turn. Moss decides whether to speak and how to phrase the reply.

On the board, a final audio chunk makes the playback session read-only while
it drains. The Agent skips keep-alives for that session and opens a new one
for the next reply without ending the voice conversation.

A task update counts as delivered only once the user has heard it: after the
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
- A request for the user to act on the device (`request_user_action`) is
  never dropped: the task waits for that action, so the request is told again
  once the user is answered, whatever their words were.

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
model = "qwen-audio-3.0-realtime-plus"
voice = "longanqian"

[voice_settings.realtime]
provider = "qwen-main"
```

Provider-specific credentials and routing fields belong under
`[voice_settings.realtime.providers.<name>]`; `[voice_settings.realtime]` contains the selected record
and session-wide options such as instructions and turn detection. See the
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
