package realtimevoice

import (
	"context"
	"encoding/json"
	"time"
)

// Provider opens provider-neutral realtime voice sessions. Implementations
// hide provider wire formats, authentication, and transport details.
type Provider interface {
	Open(context.Context, SessionConfig) (Session, error)
}

type SessionConfig struct {
	APIKey string
	// SessionID is an optional control-plane identifier. Provider-direct brokers such as Speko mint it before opening the media connection.
	SessionID    string
	Model        string
	Voice        string
	Instructions string
	// InitialMessages seed providers that accept history only at startup.
	InitialMessages   []DelegationMessage
	InputAudioFormat  string
	OutputAudioFormat string
	InputSampleRate   int
	OutputSampleRate  int
	// ThinkingLevel sets thinkingConfig; only models that support thinking use it.
	ThinkingLevel string
	// TextOutputOnly asks the provider for text replies instead of speech.
	// Benchmarks that evaluate coordination rather than audio use it; providers
	// whose models only produce audio (Gemini Live native audio) ignore it and
	// keep reporting the output transcript.
	TextOutputOnly bool
	// ScreenVideo requests a negotiated screen track, not image tool input.
	ScreenVideo bool
	Tools       []Tool
	// Only supplied for an active Skydive screen stream. Not a model tool.
	SkydiveInput SkydiveInput `json:"-"`
}

// AudioFormat describes the media exchanged with a realtime provider. The
// legacy sample-rate fields on SessionInfo remain for compatibility; new code
// should use these complete formats so channel count and sample width are not
// implicit daemon assumptions.
type AudioFormat struct {
	Encoding   string
	SampleRate int
	Channels   int
	BitDepth   int
}

// OrDefault fills the fields that the daemon needs in order to open an audio
// device. Providers can leave a field unspecified when their wire contract
// has a well-known default; callers should use the negotiated sample rate
// before falling back to a local default.
func (f AudioFormat) OrDefault(sampleRate int) AudioFormat {
	if f.SampleRate <= 0 {
		f.SampleRate = sampleRate
	}
	if f.Channels <= 0 {
		f.Channels = 1
	}
	if f.BitDepth <= 0 {
		f.BitDepth = 16
	}
	return f
}

func normalizedSequence(primary, alternate uint64) uint64 {
	if primary != 0 {
		return primary
	}
	return alternate
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type Capabilities struct {
	// EmitsSpeechEvents means the provider emits EventSpeechStarted and
	// EventSpeechStopped for input activity. Providers such as Gemini Live use
	// server VAD without exposing those boundaries, so callers may need a local
	// activity gate for admission decisions.
	EmitsSpeechEvents bool
	// SpeechStopExpectsResponse means the server starts an automatic response
	// for a valid speech turn. Keep admission closed between speech stop and
	// response start so a manual response cannot race the automatic one.
	SpeechStopExpectsResponse bool
	// ExplicitToolContinuation means the caller must invoke CreateResponse
	// after all results for a tool-bearing response have been sent.
	ExplicitToolContinuation bool
	// ToolsSurviveInterruption means a barge-in stops the reply, not its
	// running tools. The adapter can accept their results by original call ID
	// without resuming the interrupted reply.
	ToolsSurviveInterruption bool
	// ServerAuthoritativeInterruption means response output must remain active
	// until the provider reports an interruption. A local microphone energy
	// gate must not classify anonymous response output as stale on its own.
	ServerAuthoritativeInterruption bool
	// ServerAuthoritativeTurnDetection means the provider alone decides whether
	// buffered input became a user turn. The caller must not promote local audio
	// energy into a pending input turn for admission decisions.
	ServerAuthoritativeTurnDetection bool
	// InputTranscriptDisplayOnly keeps ASR captions out of turn admission,
	// response suppression and local conversation-exit decisions.
	InputTranscriptDisplayOnly bool
	CanCommitInputTurn         bool
	CanInterruptResponse       bool
	CanSendToolResult          bool
	CanContinueResponse        bool
	CanSendText                bool
	CanSendVideo               bool
	CanSendNotification        bool
	CanReplayContext           bool
}

type SessionInfo struct {
	ID                string
	InputSampleRate   int
	OutputSampleRate  int
	InputAudioFormat  AudioFormat
	OutputAudioFormat AudioFormat
	// Provider formats describe the native media contract hidden by an Aico
	// managed session. They equal the public formats on raw provider sessions.
	ProviderInputAudioFormat  AudioFormat
	ProviderOutputAudioFormat AudioFormat
	Capabilities              Capabilities
}

// InputFormatOrDefault returns the negotiated input format, falling back to
// the legacy sample-rate field and finally to defaultRate. The legacy fields
// are intentionally read here so callers do not have to know both interface
// generations.
func (i SessionInfo) InputFormatOrDefault(defaultRate int) AudioFormat {
	format := i.InputAudioFormat
	if format.SampleRate <= 0 {
		format.SampleRate = i.InputSampleRate
	}
	return format.OrDefault(defaultRate)
}

// OutputFormatOrDefault is the output-side counterpart to
// InputFormatOrDefault.
func (i SessionInfo) OutputFormatOrDefault(defaultRate int) AudioFormat {
	format := i.OutputAudioFormat
	if format.SampleRate <= 0 {
		format.SampleRate = i.OutputSampleRate
	}
	return format.OrDefault(defaultRate)
}

// newPCM16SessionInfo keeps the legacy rate fields and negotiated formats
// consistent for providers whose wire contract is signed 16-bit PCM.
func newPCM16SessionInfo(id string, inputRate, outputRate int, capabilities Capabilities) SessionInfo {
	input := (AudioFormat{Encoding: "pcm_s16le", SampleRate: inputRate}).OrDefault(16000)
	output := (AudioFormat{Encoding: "pcm_s16le", SampleRate: outputRate}).OrDefault(24000)
	return SessionInfo{
		ID: id, InputSampleRate: input.SampleRate, OutputSampleRate: output.SampleRate,
		InputAudioFormat: input, OutputAudioFormat: output,
		ProviderInputAudioFormat: input, ProviderOutputAudioFormat: output,
		Capabilities: capabilities,
	}
}

// contextItemPayload builds the `item` object for a conversation.item.create
// event, omitting fields the item does not carry. Empty values must be absent
// rather than sent as "": xAI validates `item.role` against an enum and rejects
// the whole event when a function_call item carries an empty role, which ends
// the session as soon as history replay starts.
func contextItemPayload(item ContextItem) map[string]any {
	payload := make(map[string]any, 6)
	for key, value := range map[string]string{
		"type":      item.Type,
		"role":      item.Role,
		"call_id":   item.CallID,
		"name":      item.Name,
		"arguments": item.Arguments,
		"output":    item.Output,
	} {
		if value != "" {
			payload[key] = value
		}
	}
	if item.Type == "message" {
		contentType := "input_text"
		if item.Role == "assistant" {
			contentType = "output_text"
		}
		payload["content"] = []map[string]string{{"type": contentType, "text": item.Content}}
	}
	return payload
}

// VideoSender receives one Annex B H.264 access unit per call.
type VideoSender interface {
	SendVideo(context.Context, []byte, time.Duration) error
}

// MicrophoneBuffer is optional for transports that pace queued input.
// Preroll arrives before live capture, through the ordinary SendAudio path.
type MicrophoneBuffer interface {
	ReservePreroll(time.Duration)
	DiscardBufferedAudio()
}

type Session interface {
	Info() SessionInfo
	Events() <-chan Event
	Errors() <-chan error
	Done() <-chan struct{}
	SendAudio(context.Context, []byte) error
	Close() error
}

// KeepAliveSender can maintain an otherwise idle link without creating a
// turn. Providers already pacing their own audio need no additional writes.
type KeepAliveSender interface {
	KeepAlive(context.Context) error
}

// TurnCommitter is an optional session capability for providers that accept a
// client-side end-of-turn marker. It is intentionally separate from Session:
// a provider may use server VAD and have no meaningful Commit operation.
type TurnCommitter interface {
	Commit(context.Context) error
}

// ResponseInterrupter is an optional session capability. Providers that
// perform interruption entirely on the server should not implement it.
type ResponseInterrupter interface {
	Interrupt(context.Context, ResponseInterruption) error
}

// InterruptionAckTimeoutProvider lets a provider bound how long its session
// can safely wait for the terminal acknowledgement after Interrupt succeeds.
// Providers without this capability continue using the daemon's response
// watchdog.
type InterruptionAckTimeoutProvider interface {
	InterruptionAckTimeout() time.Duration
}

// ResponseInterruption identifies how much of the current assistant audio was
// submitted for playback. Providers that keep server-side conversation audio
// can use it to remove the unheard tail after a barge-in.
type ResponseInterruption struct {
	ItemID     string
	AudioEndMS int
}

// ToolResultSender is an optional session capability for sessions that expose
// tool calls and accept their results over the same connection.
type ToolResultSender interface {
	SendToolResult(context.Context, string, string) error
}

// NotificationSender submits a user-facing reminder. The caller tracks
// playback unless the session accepts commentary.
type NotificationSender interface {
	SendNotification(context.Context, string) error
}

// NotificationSession can also generate a task report from private
// instructions. Direct speech providers must only receive prepared text.
type NotificationSession interface {
	NotificationSender
	SendTaskUpdate(ctx context.Context, instructions string) error
}

// CommentarySender sends silent Worker progress or a user-facing result.
// The provider decides whether and how to voice the result. The returned
// client event IDs identify the writes, not acceptance or a spoken reply.
type CommentarySender interface {
	SendCommentary(ctx context.Context, content, status, delegationID string) ([]string, error)
}

// ProgressCommentarySender can announce a finding without completing the
// delegation. Other Live providers continue to receive quiet progress only.
type ProgressCommentarySender interface {
	SendProgressCommentary(ctx context.Context, content, delegationID string) error
}

// Ordinary progress updates the delegation without announcing or closing it.
func liveUpdateEvent(status string) string {
	if status == "in_progress" {
		return "session.thinking.append"
	}
	return "session.commentary.append"
}

func liveCommentaryReceipt(kind, clientEventID string) []Event {
	if kind != "session.commentary.appended" || clientEventID == "" {
		return nil
	}
	return []Event{{Kind: EventCommentaryAccepted, ItemID: clientEventID}}
}

// DelegationCanceller is optional: not every Live protocol accepts an
// explicit client command to retire a delegation.
type DelegationCanceller interface {
	CancelDelegation(ctx context.Context, id string) error
}

// ResponseContinuer is an optional capability for providers that require an
// explicit follow-up after client tool results (or similar deferred turns).
// It is independent from text injection: a voice-only adapter may continue
// tool turns without accepting SendText.
type ResponseContinuer interface {
	CreateResponse(context.Context) error
}

// TextSession is an optional capability for injecting text and explicitly
// starting a response. Provider-direct brokers may return the native session
// capability when the selected upstream supports text injection; callers must
// feature-detect it. TextSession includes ResponseContinuer.
type TextSession interface {
	Session
	SendText(context.Context, string) error
	CreateResponse(context.Context) error
}

// ContextReplayer is independent from TextSession because a provider may
// accept text injection while using a server-managed conversation history.
// Implementations should preserve item order and return the first write error.
type ContextReplayer interface {
	ReplayContext(context.Context, []ContextItem) error
}

type ContextItem struct {
	Role    string
	Content string
	// ReplayReference marks daemon-generated notices, transcripts and time notes.
	// Pair-only providers must not mistake these for unanswered user turns.
	ReplayReference bool
	// Images go with a user message, after Content, for a session whose
	// model SupportsImageInput reports. Other adapters ignore them.
	Images    []Image
	Type      string
	CallID    string
	Name      string
	Arguments string
	Output    string
}

type EventKind string

const (
	EventReady             EventKind = "ready"
	EventAudio             EventKind = "audio"
	EventSpeechStarted     EventKind = "speech_started"
	EventSpeechStopped     EventKind = "speech_stopped"
	EventInputCommitted    EventKind = "input_committed"
	EventTranscriptDelta   EventKind = "transcript_delta"
	EventTranscriptFinal   EventKind = "transcript_final"
	EventTranscriptFailed  EventKind = "transcript_failed"
	EventResponseStarted   EventKind = "response_started"
	EventResponseDone      EventKind = "response_done"
	EventResponseCancelled EventKind = "response_cancelled"
	EventInterruption      EventKind = "interruption"
	EventToolCall          EventKind = "tool_call"
	// EventToolCallCancelled cancels only the invocation identified by CallID.
	EventToolCallCancelled  EventKind = "tool_call_cancelled"
	EventDelegationCreated  EventKind = "delegation_created"
	EventDelegationGet      EventKind = "delegation_get"
	EventDelegationCancel   EventKind = "delegation_cancel"
	EventCommentaryAccepted EventKind = "commentary_accepted"
	EventUsage              EventKind = "usage"
	EventError              EventKind = "error"
	// EventResponseRejected reports that the provider refused a requested
	// response because its own response (for example to speech it just
	// detected) is already running. The session is still healthy; the
	// request can be made again once that response ends.
	EventResponseRejected EventKind = "response_rejected"
	// EventTurnResponseMissed reports that the provider committed a user turn
	// but created no response for it, because a response the session had
	// requested was still running. The session is still healthy; the turn
	// needs a response requested explicitly.
	EventTurnResponseMissed EventKind = "turn_response_missed"
	EventClosed             EventKind = "closed"
)

// TranscriptPairWindow bounds inference when a provider does not explicitly
// link a delegation to a caller's audio interval.
const TranscriptPairWindow = 5 * time.Second

// Delegation IDs are scoped to a live session, not Worker task or tool call IDs.
type Delegation struct {
	ID string `json:"delegation_id"`
	// An explicit correction owns a new ID but must revise this delegation.
	TargetID string `json:"target_delegation_id,omitempty"`
	// Queries and targeted cancellations reply on ID. An empty query means
	// all work in this session. Legacy cancellations use ID as the target.
	TargetIDs []string `json:"-"`
	// Local chat attribution, not a provider event ID or input to the router.
	TurnID string `json:"-"`
	// Compare the delegated objective with recent same-turn speech before direct input.
	CallerText    string `json:"-"`
	CallerPartial bool   `json:"-"`
	CallerTooLong bool   `json:"-"`
	// Metadata-only delegations have no separate cancellation event. The
	// router must infer the requested action from fresh caller input.
	FromTranscript bool `json:"from_transcript,omitempty"`
	// Supplement marks a new, deduplicated update for the same delegation.
	Supplement bool                `json:"supplement,omitempty"`
	Objective  string              `json:"objective,omitempty"`
	Reason     string              `json:"reason,omitempty"`
	Context    []DelegationMessage `json:"context,omitempty"`
	// The client supplies only the files sent with this turn.
	Attachments []DelegationAttachment `json:"attachments,omitempty"`
}

type DelegationAttachment struct {
	Path     string `json:"path"`
	MIMEType string `json:"mime_type,omitempty"`
}

type DelegationMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type Event struct {
	// Duplex adapters correlate a local final and its native delegation.
	// Other providers may have only a transcript item ID or speech events.
	AudioTurn      uint64 `json:"-"`
	HistoryOnly    bool   `json:"-"`          // Consumed or flushed input must not start work.
	SyntheticFinal bool   `json:"-"`          // Adapter-synthesized flush without a confirmed speech boundary.
	LateTranscript bool   `json:",omitempty"` // Output for the just-completed response.
	Revised        bool   `json:"-"`          // Text replaces the item's earlier partial transcript.
	Kind           EventKind
	Delegation     *Delegation
	SessionID      string
	ResponseID     string
	ItemID         string
	PreviousItemID string
	Sequence       uint64
	CallID         string
	Name           string
	Arguments      string
	Text           string
	TextSource     string
	textSeparator  string // Between independent text blocks in a turn; empty for streaming deltas.
	PCM            []byte
	Role           string
	Final          bool
	At             string
	Status         string
	AudioStartMS   int
	AudioEndMS     int
	Error          error
	Usage          Usage
}

type Usage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
}
