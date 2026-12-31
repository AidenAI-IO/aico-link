package realtimevoice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/gorilla/websocket"
)

const (
	DefaultGeminiLiveEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	DefaultGeminiLiveModel    = "gemini-3.1-flash-live-preview"
	Gemini38LiveModel         = "gemini-3.8-live"
	Gemini38ThinkingModel     = "gemini-3.8-live-extended-thinking"
	geminiVertexLivePath      = "/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"
)

func geminiModelID(model string) string {
	model = strings.TrimSpace(model)
	if index := strings.LastIndex(model, "/"); index >= 0 {
		model = model[index+1:]
	}
	return model
}

// geminiExtendedThinkingModelIDs lists Gemini Live models that use the
// extended-thinking wire protocol. Backend-agent routing is configured
// independently.
var geminiExtendedThinkingModelIDs = map[string]struct{}{
	Gemini38ThinkingModel: {},
}

func IsGemini38ExtendedThinkingModel(model string) bool {
	_, ok := geminiExtendedThinkingModelIDs[geminiModelID(model)]
	return ok
}

// GeminiProvider is the native Google Gemini Live adapter. AuthMode selects
// the Gemini Developer API (api_key) or Vertex AI (vertex/OAuth) wire path.
type GeminiProvider struct {
	Endpoint    string
	Dialer      *websocket.Dialer
	EventBuffer int
	AuthMode    string
	ProjectID   string
	Location    string
	// DelegatedCredential makes the adapter pass the Speko-minted token as access_token.
	DelegatedCredential bool
}

func (p GeminiProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("gemini live: APIKey is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = DefaultGeminiLiveModel
	}
	setupModel, err := p.setupModel(model)
	if err != nil {
		return nil, err
	}
	endpoint, err := p.endpoint(model, cfg.APIKey)
	if err != nil {
		return nil, err
	}
	d := p.Dialer
	if d == nil {
		d = websocket.DefaultDialer
	}
	// Observe the actual dialer's selection without logging credential-bearing URLs
	// or mutating the shared default dialer.
	dialer := *d
	if d.Proxy != nil {
		selectProxy := d.Proxy
		dialer.Proxy = func(req *http.Request) (*url.URL, error) {
			selected, proxyErr := selectProxy(req)
			logging.Infof("agent", "gemini", "realtime connection route: proxy_selected=%t proxy_selection_failed=%t", selected != nil, proxyErr != nil)
			return selected, proxyErr
		}
	} else {
		logging.Infof("agent", "gemini", "realtime connection route: proxy_selected=false")
	}
	d = &dialer
	conn, resp, err := providerretry.Dial(ctx, d, endpoint, p.headers(cfg.APIKey))
	if err != nil {
		return nil, dialError("gemini live", resp, err)
	}
	inputRate := cfg.InputSampleRate
	if inputRate <= 0 {
		inputRate = 16000
	}
	outputRate := cfg.OutputSampleRate
	if outputRate <= 0 {
		outputRate = 24000
	}
	transport := newJSONWebSocketTransport(conn, "gemini live", p.EventBuffer)
	s := &geminiSession{
		jsonWebSocketTransport: transport,
		toolNames:              make(map[string]string),
		info: newPCM16SessionInfo(cfg.SessionID, inputRate, outputRate, Capabilities{
			ServerAuthoritativeInterruption:  true,
			ServerAuthoritativeTurnDetection: IsGemini38ExtendedThinkingModel(model),
		}),
		inputRate:        inputRate,
		extendedThinking: IsGemini38ExtendedThinkingModel(model),
	}
	transport.start(s.translate)
	setupMsg := buildGeminiSetup(cfg, setupModel)
	if debugJSON, err := json.Marshal(setupMsg); err == nil {
		logging.Debugf("agent", "gemini", "setup message: session_id=%s json=%s", cfg.SessionID, string(debugJSON))
	}
	if err := s.writeJSON(ctx, setupMsg); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := waitGeminiReady(ctx, s); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (p GeminiProvider) endpoint(model, apiKey string) (string, error) {
	authMode, err := p.authMode()
	if err != nil {
		return "", err
	}
	raw := strings.TrimSpace(p.Endpoint)
	if raw == "" {
		if authMode == "vertex" {
			if err := validateGeminiVertexPart("location", p.Location); err != nil {
				return "", err
			}
			raw = "wss://" + strings.TrimSpace(p.Location) + "-aiplatform.googleapis.com" + geminiVertexLivePath
		} else {
			raw = DefaultGeminiLiveEndpoint
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("gemini live: parse endpoint: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("gemini live: endpoint must use ws:// or https://, got %q", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		if authMode == "vertex" {
			u.Path = geminiVertexLivePath
		} else {
			u.Path = "/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
		}
	}
	q := u.Query()
	delegated := authMode == "delegated" || q.Get("access_token") != ""
	if authMode == "vertex" {
		q.Del("key")
		q.Del("access_token")
	} else if delegated {
		q.Del("key")
		q.Set("access_token", apiKey)
	} else if q.Get("key") == "" {
		q.Set("key", apiKey)
	}
	// Speko delegated credentials are accepted by Gemini's constrained Live endpoint.
	if delegated && strings.HasSuffix(u.Path, "BidiGenerateContent") && !strings.HasSuffix(u.Path, "BidiGenerateContentConstrained") {
		u.Path += "Constrained"
	}
	_ = model // The Live API selects the model in the initial setup message.
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (p GeminiProvider) authMode() (string, error) {
	mode := strings.ToLower(strings.TrimSpace(p.AuthMode))
	if p.DelegatedCredential {
		if mode != "" && mode != "delegated" {
			return "", errors.New("gemini live: delegated credentials cannot be combined with an explicit auth mode")
		}
		return "delegated", nil
	}
	switch mode {
	case "", "api_key", "apikey":
		return "api_key", nil
	case "vertex", "oauth":
		return "vertex", nil
	default:
		return "", fmt.Errorf("gemini live: unsupported auth mode %q", p.AuthMode)
	}
}

func (p GeminiProvider) headers(credential string) http.Header {
	mode, _ := p.authMode()
	if mode != "vertex" {
		return nil
	}
	header := make(http.Header, 1)
	header.Set("Authorization", bearer(credential))
	return header
}

func (p GeminiProvider) setupModel(model string) (string, error) {
	mode, err := p.authMode()
	if err != nil {
		return "", err
	}
	if mode != "vertex" || strings.HasPrefix(model, "projects/") {
		return model, nil
	}
	if err := validateGeminiVertexPart("project_id", p.ProjectID); err != nil {
		return "", err
	}
	if err := validateGeminiVertexPart("location", p.Location); err != nil {
		return "", err
	}
	return fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s", strings.TrimSpace(p.ProjectID), strings.TrimSpace(p.Location), model), nil
}

func validateGeminiVertexPart(name, value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("gemini live: Vertex %s is required", name)
	}
	if strings.ContainsAny(value, "/?#") {
		return fmt.Errorf("gemini live: invalid Vertex %s %q", name, value)
	}
	return nil
}

type geminiSetupMessage struct {
	Setup geminiSetup `json:"setup"`
}

type geminiSetup struct {
	Model             string                   `json:"model"`
	GenerationConfig  geminiGenerationConfig   `json:"generationConfig"`
	SystemInstruction *geminiSystemInstruction `json:"systemInstruction,omitempty"`
	Tools             []geminiTool             `json:"tools,omitempty"`
	// Gemini Live enables transcription by the presence of these keys, and an
	// empty object is the documented way to request it with default settings.
	// omitempty would drop an empty map and silently disable transcription, so
	// these are always serialized. A nil map still marshals as null, which the
	// API treats as "not requested".
	InputAudioTranscription  map[string]any `json:"inputAudioTranscription"`
	OutputAudioTranscription map[string]any `json:"outputAudioTranscription"`
}

type geminiGenerationConfig struct {
	ResponseModalities []string              `json:"responseModalities"`
	SpeechConfig       *geminiSpeechConfig   `json:"speechConfig,omitempty"`
	ThinkingConfig     *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel"`
}

type geminiSpeechConfig struct {
	VoiceConfig geminiVoiceConfig `json:"voiceConfig"`
}

type geminiVoiceConfig struct {
	PrebuiltVoiceConfig geminiPrebuiltVoiceConfig `json:"prebuiltVoiceConfig"`
}

type geminiPrebuiltVoiceConfig struct {
	VoiceName string `json:"voiceName"`
}

type geminiSystemInstruction struct {
	Parts []geminiTextPart `json:"parts"`
}

type geminiTextPart struct {
	Text string `json:"text"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations"`
}

type geminiFunctionDeclaration struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description,omitempty"`
	Behavior             string          `json:"behavior,omitempty"`
	Parameters           json.RawMessage `json:"parameters,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

func buildGeminiSetup(cfg SessionConfig, model string) geminiSetupMessage {
	if !strings.HasPrefix(model, "models/") && !strings.HasPrefix(model, "projects/") {
		model = "models/" + model
	}
	setup := geminiSetup{
		Model:                    model,
		GenerationConfig:         geminiGenerationConfig{ResponseModalities: []string{"AUDIO"}},
		InputAudioTranscription:  map[string]any{},
		OutputAudioTranscription: map[string]any{},
	}
	// Thinking is a model capability and is independent of backend-agent routing.
	if IsGemini38ExtendedThinkingModel(model) {
		level := strings.ToUpper(strings.TrimSpace(cfg.ThinkingLevel))
		if level == "" {
			level = "LOW"
		}
		setup.GenerationConfig.ThinkingConfig = &geminiThinkingConfig{ThinkingLevel: level}
		logging.Infof("agent", "gemini", "extended thinking model detected: model=%s thinking_level=%s", model, level)
	}
	if strings.TrimSpace(cfg.Voice) != "" {
		setup.GenerationConfig.SpeechConfig = &geminiSpeechConfig{VoiceConfig: geminiVoiceConfig{PrebuiltVoiceConfig: geminiPrebuiltVoiceConfig{VoiceName: cfg.Voice}}}
	}
	if strings.TrimSpace(cfg.Instructions) != "" {
		setup.SystemInstruction = &geminiSystemInstruction{Parts: []geminiTextPart{{Text: cfg.Instructions}}}
	}
	for _, tool := range cfg.Tools {
		declaration := geminiFunctionDeclaration{Name: tool.Name, Description: tool.Description}
		if IsGemini38ExtendedThinkingModel(model) {
			// Extended Thinking currently follows the Live API's restricted Schema
			// wire shape. Sending parametersJsonSchema is accepted by setup but the
			// model treats its internal tool plan as text instead of emitting toolCall.
			declaration.Behavior = "NON_BLOCKING"
			declaration.Parameters = geminiRestrictedParameters(tool.Parameters)
		} else {
			// Other Gemini Live models accept full JSON Schema here. Keep this path
			// unchanged so richer schemas and their existing tool behavior remain intact.
			declaration.ParametersJSONSchema = tool.Parameters
		}
		setup.Tools = append(setup.Tools, geminiTool{FunctionDeclarations: []geminiFunctionDeclaration{declaration}})
	}
	return geminiSetupMessage{Setup: setup}
}

func geminiRestrictedParameters(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var schema any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return raw
	}
	normalized := normalizeGeminiRestrictedSchema(schema)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return raw
	}
	return encoded
}

func normalizeGeminiRestrictedSchema(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, child := range typed {
			switch key {
			case "additionalProperties", "examples", "exclusiveMinimum", "exclusiveMaximum":
				continue
			case "type":
				if schemaType, ok := child.(string); ok {
					normalized[key] = strings.ToUpper(schemaType)
					continue
				}
			}
			normalized[key] = normalizeGeminiRestrictedSchema(child)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, child := range typed {
			normalized[index] = normalizeGeminiRestrictedSchema(child)
		}
		return normalized
	default:
		return value
	}
}

type geminiSession struct {
	*jsonWebSocketTransport
	info                SessionInfo
	inputRate           int
	extendedThinking    bool
	infoMu              sync.RWMutex
	responseMu          sync.Mutex
	responseActive      bool
	responseCompleted   bool
	responseInterrupted bool
	// discardOutput drops standalone output after an interrupted reply until
	// new input, a requested response, a tool result or a model turn starts
	// the next one.
	discardOutput bool
	earlyOutput   []Event
	// awaitingToolResults holds the calls of the current interaction that have
	// no toolResponse yet. Gemini continues the interaction itself after the
	// results, and sends one turnComplete once that continuation ends, even
	// when it is empty. A turnComplete that arrives while results are still
	// owed ends only the tool generation, not the interaction.
	awaitingToolResults map[string]struct{}
	toolMu              sync.Mutex
	toolNames           map[string]string
	// userTranscript accumulates inputTranscription deltas for the current user
	// turn. Gemini Live never marks an input transcript as finished, so the turn
	// boundary is the only place a final transcript can be emitted.
	userTranscriptMu sync.Mutex
	userTranscript   strings.Builder
}

// startResponseLocked releases early output only after the user transcript
// has been finalized. The caller holds responseMu.
func (s *geminiSession) startResponseLocked(events []Event) []Event {
	s.responseActive = true
	s.responseCompleted = false
	s.responseInterrupted = false
	s.discardOutput = false
	events = append(events, Event{Kind: EventResponseStarted})
	events = append(events, s.earlyOutput...)
	s.earlyOutput = nil
	return events
}

// takeUserTranscript returns the accumulated user transcript and clears it.
func (s *geminiSession) takeUserTranscript() string {
	s.userTranscriptMu.Lock()
	defer s.userTranscriptMu.Unlock()
	text := strings.TrimSpace(s.userTranscript.String())
	s.userTranscript.Reset()
	return text
}

// appendUserTranscript accumulates one inputTranscription delta.
func (s *geminiSession) appendUserTranscript(text string) {
	s.userTranscriptMu.Lock()
	defer s.userTranscriptMu.Unlock()
	s.userTranscript.WriteString(text)
}

// finalUserTranscriptEvent drains the accumulated user turn into a final
// transcript event. It returns false when nothing has been accumulated.
func (s *geminiSession) finalUserTranscriptEvent() (Event, bool) {
	text := s.takeUserTranscript()
	if text == "" {
		return Event{}, false
	}
	return Event{Kind: EventTranscriptFinal, Role: "user", Text: text, TextSource: "audio", Final: true}, true
}

func (s *geminiSession) Info() SessionInfo {
	s.infoMu.RLock()
	defer s.infoMu.RUnlock()
	return s.info
}

// BidiGenerateContent counts client messages, not WebSocket ping frames.
// https://ai.google.dev/gemini-api/docs/live-api/session-management#inactivity-timeout
func (s *geminiSession) KeepAlive(ctx context.Context) error {
	return sendIdleSilence(ctx, s)
}

func (s *geminiSession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	rate := s.inputRate
	if rate <= 0 {
		rate = 16000
	}
	return s.writeJSON(ctx, map[string]any{"realtimeInput": map[string]any{
		"audio": map[string]string{"mimeType": fmt.Sprintf("audio/pcm;rate=%d", rate), "data": base64.StdEncoding.EncodeToString(pcm)},
	}})
}
func (s *geminiSession) SendToolResult(ctx context.Context, id, output string) error {
	return s.SendToolResultWithImages(ctx, id, output, nil)
}

// SendToolResultWithImages returns a tool result whose images ride in the
// function response's inlineData parts, which Gemini 3 Live models read with
// the result.
func (s *geminiSession) SendToolResultWithImages(ctx context.Context, id, output string, images []Image) error {
	s.toolMu.Lock()
	name := s.toolNames[id]
	s.toolMu.Unlock()
	// Settle the call before the write: the continuation's turnComplete can
	// arrive as soon as Gemini reads the response.
	s.settleToolCall(id)
	// The result starts a continuation, whose text is not late output of the
	// reply that made the call.
	s.responseMu.Lock()
	s.responseCompleted = false
	s.discardOutput = false
	s.responseMu.Unlock()
	functionResponse := geminiFunctionResponse(id, name, output, images)
	if s.extendedThinking {
		// NON_BLOCKING tools need scheduling; INTERRUPT surfaces the result immediately.
		functionResponse["response"].(map[string]any)["scheduling"] = "INTERRUPT"
	}
	return s.writeJSON(ctx, map[string]any{"toolResponse": map[string]any{
		"functionResponses": []map[string]any{functionResponse},
	}})
}

// settleToolCall records that a call no longer owes the server a result.
func (s *geminiSession) settleToolCall(id string) {
	s.responseMu.Lock()
	delete(s.awaitingToolResults, id)
	s.responseMu.Unlock()
}

func geminiFunctionResponse(id, name, output string, images []Image) map[string]any {
	result := any(output)
	var decoded any
	if json.Unmarshal([]byte(output), &decoded) == nil {
		result = decoded
	}
	responseBody := map[string]any{"result": result}
	functionResponse := map[string]any{"id": id, "response": responseBody}
	if name != "" {
		functionResponse["name"] = name
	}
	if len(images) > 0 {
		captions := make([]string, 0, len(images))
		parts := make([]map[string]any, 0, len(images))
		for _, image := range images {
			if caption := strings.TrimSpace(image.Caption); caption != "" {
				captions = append(captions, caption)
			}
			parts = append(parts, geminiInlineDataPart(image))
		}
		if len(captions) > 0 {
			responseBody["image_caption"] = strings.Join(captions, "\n")
		}
		functionResponse["parts"] = parts
	}
	return functionResponse
}

func geminiInlineDataPart(image Image) map[string]any {
	return map[string]any{"inlineData": map[string]string{
		"mimeType": image.mimeType(), "data": base64.StdEncoding.EncodeToString(image.Data),
	}}
}

func (s *geminiSession) SendText(ctx context.Context, text string) error {
	return s.SendTextWithImages(ctx, text, nil)
}

func (s *geminiSession) SendTextWithImages(ctx context.Context, text string, images []Image) error {
	return s.writeJSON(ctx, map[string]any{"clientContent": map[string]any{
		"turns":        []map[string]any{{"role": "user", "parts": geminiMessageParts(ContextItem{Content: text, Images: images})}},
		"turnComplete": false,
	}})
}
func (s *geminiSession) CreateResponse(ctx context.Context) error {
	// Text chats and task updates have no input transcription to open the turn.
	s.responseMu.Lock()
	s.responseCompleted = false
	s.discardOutput = false
	s.responseMu.Unlock()
	return s.writeJSON(ctx, map[string]any{"clientContent": map[string]any{"turnComplete": true}})
}

// ClientContent interrupts current generation; turnComplete=false asks the
// server to wait for further input instead of generating a new answer. Unlike
// activityStart, this does not require disabling automatic activity detection.
// Completion is acknowledged asynchronously by interrupted -> turnComplete.
func (s *geminiSession) Interrupt(ctx context.Context, _ ResponseInterruption) error {
	return s.writeJSON(ctx, map[string]any{"clientContent": map[string]any{"turnComplete": false}})
}

func (s *geminiSession) InterruptionAckTimeout() time.Duration {
	return 3 * time.Second
}

func (s *geminiSession) ReplayContext(ctx context.Context, items []ContextItem) error {
	if len(items) == 0 {
		return nil
	}
	toolNames := make(map[string]string)
	turns := make([]map[string]any, 0, len(items))
	for _, item := range items {
		switch item.Type {
		case "message":
			role := "user"
			if item.Role == "assistant" || item.Role == "model" {
				role = "model"
			}
			turns = append(turns, map[string]any{
				"role":  role,
				"parts": geminiMessageParts(item),
			})
		case "function_call":
			args := any(map[string]any{})
			if strings.TrimSpace(item.Arguments) != "" {
				if err := json.Unmarshal([]byte(item.Arguments), &args); err != nil {
					return fmt.Errorf("gemini live: replay function call %q arguments: %w", item.CallID, err)
				}
			}
			toolNames[item.CallID] = item.Name
			turns = append(turns, map[string]any{
				"role": "model",
				"parts": []map[string]any{{"functionCall": map[string]any{
					"id": item.CallID, "name": item.Name, "args": args,
				}}},
			})
		case "function_call_output":
			turns = append(turns, map[string]any{
				"role": "user",
				"parts": []map[string]any{{"functionResponse": geminiFunctionResponse(
					item.CallID, toolNames[item.CallID], item.Output, item.Images,
				)}},
			})
		default:
			return fmt.Errorf("gemini live: cannot replay context item type %q", item.Type)
		}
	}
	return s.writeJSON(ctx, map[string]any{"clientContent": map[string]any{
		"turns": turns, "turnComplete": false,
	}})
}

// geminiMessageParts replays a message as text followed by its images, each
// after its caption, sending no empty text part.
func geminiMessageParts(item ContextItem) []map[string]any {
	parts := make([]map[string]any, 0, 1+2*len(item.Images))
	if item.Content != "" || len(item.Images) == 0 {
		parts = append(parts, map[string]any{"text": item.Content})
	}
	for _, image := range item.Images {
		if caption := strings.TrimSpace(image.Caption); caption != "" {
			parts = append(parts, map[string]any{"text": caption})
		}
		parts = append(parts, geminiInlineDataPart(image))
	}
	return parts
}

func waitGeminiReady(ctx context.Context, s *geminiSession) error {
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("gemini live: timed out waiting for setupComplete: %w", context.DeadlineExceeded)
		case err, ok := <-s.errs:
			if !ok {
				return errors.New("gemini live: event stream closed")
			}
			if err != nil {
				return err
			}
		case event, ok := <-s.events:
			if !ok {
				return errors.New("gemini live: event stream closed")
			}
			if event.Kind == EventError {
				return event.Error
			}
			if event.Kind == EventReady {
				return nil
			}
		}
	}
}

func (s *geminiSession) translate(body []byte) []Event {
	var envelope struct {
		ResponseID       string               `json:"responseId"`
		ResponseIDSnake  string               `json:"response_id"`
		ItemID           string               `json:"itemId"`
		ItemIDSnake      string               `json:"item_id"`
		Sequence         uint64               `json:"sequence"`
		SequenceNumber   uint64               `json:"sequence_number"`
		SetupComplete    json.RawMessage      `json:"setupComplete"`
		ServerContent    *geminiServerContent `json:"serverContent"`
		ToolCall         *geminiToolCall      `json:"toolCall"`
		ToolCancellation *struct {
			IDs []string `json:"ids"`
		} `json:"toolCallCancellation"`
		UsageMetadata *geminiUsageMetadata `json:"usageMetadata"`
		GoAway        *struct {
			TimeLeft string `json:"timeLeft"`
		} `json:"goAway"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return []Event{{Kind: EventError, Error: fmt.Errorf("gemini live: decode event: %w", err)}}
	}
	// Raw frames can contain transcripts, tool arguments, and audio data; only
	// emit them when explicitly requested for a local protocol investigation.
	if len(body) <= 4000 {
		logging.Debugf("agent", "gemini", "raw response: %s", string(body))
	} else {
		logging.Debugf("agent", "gemini", "raw response (truncated): %s", string(body[:4000]))
	}
	if len(envelope.SetupComplete) > 0 {
		return []Event{{Kind: EventReady}}
	}
	if envelope.Error != nil {
		return []Event{{Kind: EventError, Error: providerServerError(body, envelope.Error.Message)}}
	}
	var events []Event
	usageEmitted := false
	if envelope.ServerContent != nil {
		content := envelope.ServerContent
		s.responseMu.Lock()
		// Interruption changes the ownership of a same-frame input transcript: it
		// is the beginning of the new user turn, not late refinement of the turn
		// whose response was just cut off.
		if content.Interrupted {
			events = append(events, Event{Kind: EventInterruption, At: "assistant"})
			if s.responseActive || len(s.earlyOutput) > 0 {
				s.discardOutput = true
			}
			s.responseActive = false
			s.responseInterrupted = true
			s.responseCompleted = false
			s.earlyOutput = nil
			s.awaitingToolResults = nil
		}
		// Accumulate the user transcript only while no response is in flight.
		// Gemini keeps refining a transcript after the model has already started
		// answering, and those late frames belong to the turn that was finalized
		// when the response began. Accumulating them would file a second, usually
		// worse, user message for the same speech.
		if content.InputTranscription != nil && content.InputTranscription.Text != "" && !s.responseActive {
			s.responseCompleted = false
			s.discardOutput = false
			s.appendUserTranscript(content.InputTranscription.Text)
			events = append(events, Event{Kind: EventTranscriptDelta, Role: "user", Text: content.InputTranscription.Text, TextSource: "audio"})
		}
		// Gemini can send output before the last input delta. Keep collecting
		// input until modelTurn (or turnComplete for a transcript-only reply).
		if transcript := content.OutputTranscription; transcript != nil && transcript.Text != "" {
			// finished marks the last chunk; its text is not the whole reply. A
			// final event would replace the text already streamed.
			output := Event{Kind: EventTranscriptDelta, Role: "assistant", Text: transcript.Text, TextSource: "audio"}
			// Standalone output after completion belongs to the previous reply
			// until new input or a model turn establishes the next one.
			output.LateTranscript = s.responseCompleted && content.ModelTurn == nil
			if s.responseActive || output.LateTranscript {
				events = append(events, output)
			} else if (!s.responseInterrupted && !s.discardOutput) || content.ModelTurn != nil {
				s.earlyOutput = append(s.earlyOutput, output)
			}
		}
		if !s.responseActive && (content.ModelTurn != nil || content.TurnComplete) {
			if final, ok := s.finalUserTranscriptEvent(); ok {
				events = append(events, final)
			}
			if content.ModelTurn != nil || len(s.earlyOutput) > 0 {
				events = s.startResponseLocked(events)
			}
		}
		s.responseMu.Unlock()
		if content.ModelTurn != nil {
			for _, part := range content.ModelTurn.Parts {
				if part.InlineData != nil && part.InlineData.Data != "" {
					pcm, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
					if err != nil {
						return append(events, Event{Kind: EventError, Error: fmt.Errorf("gemini live: decode audio delta: %w", err)})
					}
					if rate := pcmRate(part.InlineData.MIMEType); rate > 0 {
						s.infoMu.Lock()
						s.info.OutputSampleRate = rate
						s.info.OutputAudioFormat.SampleRate = rate
						s.infoMu.Unlock()
					}
					events = append(events, Event{Kind: EventAudio, PCM: pcm})
				}
				if part.Text != "" {
					events = append(events, Event{Kind: EventTranscriptDelta, Role: "assistant", Text: part.Text, TextSource: "text"})
				}
			}
		}
		if content.TurnComplete {
			if envelope.UsageMetadata != nil {
				events = append(events, Event{Kind: EventUsage, Usage: Usage{InputTokens: envelope.UsageMetadata.PromptTokenCount, OutputTokens: envelope.UsageMetadata.ResponseTokenCount, TotalTokens: envelope.UsageMetadata.TotalTokenCount}})
				usageEmitted = true
			}
			s.responseMu.Lock()
			if s.extendedThinking {
				// IDLE completes the interaction; REQUIRES_ACTION is a deprecated alias.
				if content.InteractionStatus == "IDLE" || content.InteractionStatus == "REQUIRES_ACTION" {
					if s.responseInterrupted {
						events = append(events, Event{Kind: EventResponseCancelled, Status: "cancelled"})
					} else {
						s.responseCompleted = true
						events = append(events, Event{Kind: EventResponseDone, Status: "completed"})
					}
					s.responseActive = false
					s.responseInterrupted = false
					s.awaitingToolResults = nil
				}
				// IN_PROGRESS or an absent status keeps the interaction open.
			} else if len(s.awaitingToolResults) > 0 && !s.responseInterrupted {
				// Results are still owed, so this ends only the tool generation.
				// Gemini continues on its own once they arrive, and that
				// continuation's turnComplete ends the interaction, which keeps
				// chained calls such as query -> create in one response.
			} else {
				if s.responseInterrupted {
					events = append(events, Event{Kind: EventResponseCancelled, Status: "cancelled"})
				} else {
					s.responseCompleted = true
					events = append(events, Event{Kind: EventResponseDone, Status: "completed"})
				}
				s.responseActive = false
				s.responseInterrupted = false
				s.awaitingToolResults = nil
			}
			s.responseMu.Unlock()
		}
	}
	if envelope.ToolCall != nil {
		s.responseMu.Lock()
		for _, call := range envelope.ToolCall.FunctionCalls {
			if s.awaitingToolResults == nil {
				s.awaitingToolResults = make(map[string]struct{})
			}
			s.awaitingToolResults[call.ID] = struct{}{}
		}
		if !s.responseActive {
			if final, ok := s.finalUserTranscriptEvent(); ok {
				events = append(events, final)
			}
			events = s.startResponseLocked(events)
		}
		s.responseMu.Unlock()
		for _, call := range envelope.ToolCall.FunctionCalls {
			s.toolMu.Lock()
			s.toolNames[call.ID] = call.Name
			s.toolMu.Unlock()
			args, err := json.Marshal(call.Args)
			if err != nil {
				events = append(events, Event{Kind: EventError, Error: err})
				continue
			}
			events = append(events, Event{Kind: EventToolCall, CallID: call.ID, Name: call.Name, Arguments: string(args)})
		}
	}
	if envelope.ToolCancellation != nil {
		for _, id := range envelope.ToolCancellation.IDs {
			if id == "" {
				continue
			}
			s.toolMu.Lock()
			delete(s.toolNames, id)
			s.toolMu.Unlock()
			s.settleToolCall(id)
			events = append(events, Event{Kind: EventToolCallCancelled, CallID: id})
		}
	}
	if envelope.UsageMetadata != nil && !usageEmitted {
		events = append(events, Event{Kind: EventUsage, Usage: Usage{InputTokens: envelope.UsageMetadata.PromptTokenCount, OutputTokens: envelope.UsageMetadata.ResponseTokenCount, TotalTokens: envelope.UsageMetadata.TotalTokenCount}})
	}
	if envelope.GoAway != nil {
		// Gemini Live caps session lifetime and announces the cutoff rather than
		// failing, so this is reported as rotation. The caller decides whether to
		// reconnect; reporting a generic error would make a scheduled handover
		// look like a fault.
		events = append(events, Event{Kind: EventError, Error: fmt.Errorf("%w: gemini live ends this session in %s", ErrSessionRotated, envelope.GoAway.TimeLeft)})
	}
	responseID := envelope.ResponseID
	if responseID == "" {
		responseID = envelope.ResponseIDSnake
	}
	itemID := envelope.ItemID
	if itemID == "" {
		itemID = envelope.ItemIDSnake
	}
	sequence := normalizedSequence(envelope.Sequence, envelope.SequenceNumber)
	for index := range events {
		if events[index].ResponseID == "" {
			events[index].ResponseID = responseID
		}
		if events[index].ItemID == "" {
			events[index].ItemID = itemID
		}
		if events[index].Sequence == 0 {
			events[index].Sequence = sequence
		}
	}
	return events
}

type geminiServerContent struct {
	ModelTurn           *geminiModelTurn     `json:"modelTurn"`
	InputTranscription  *geminiTranscription `json:"inputTranscription"`
	OutputTranscription *geminiTranscription `json:"outputTranscription"`
	TurnComplete        bool                 `json:"turnComplete"`
	Interrupted         bool                 `json:"interrupted"`
	InteractionStatus   string               `json:"interactionStatus,omitempty"` // IDLE | IN_PROGRESS (Gemini 3.8 Extended Thinking)
}

type geminiModelTurn struct {
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text       string            `json:"text,omitempty"`
	InlineData *geminiInlineData `json:"inlineData,omitempty"`
}

type geminiInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiTranscription struct {
	Text     string `json:"text"`
	Finished bool   `json:"finished"`
}

type geminiToolCall struct {
	FunctionCalls []geminiFunctionCall `json:"functionCalls"`
}

type geminiFunctionCall struct {
	ID   string         `json:"id"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type geminiUsageMetadata struct {
	PromptTokenCount   int `json:"promptTokenCount"`
	ResponseTokenCount int `json:"responseTokenCount"`
	TotalTokenCount    int `json:"totalTokenCount"`
}

func pcmRate(mime string) int {
	idx := strings.Index(strings.ToLower(mime), "rate=")
	if idx < 0 {
		return 0
	}
	raw := mime[idx+len("rate="):]
	if end := strings.IndexAny(raw, "; ,"); end >= 0 {
		raw = raw[:end]
	}
	rate, _ := strconv.Atoi(raw)
	return rate
}

var _ Provider = GeminiProvider{}
var _ TextSession = (*geminiSession)(nil)
var _ ResponseInterrupter = (*geminiSession)(nil)
var _ ContextReplayer = (*geminiSession)(nil)
