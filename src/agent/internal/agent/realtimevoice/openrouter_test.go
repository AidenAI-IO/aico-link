package realtimevoice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOpenRouterGASessionLifecycle(t *testing.T) {
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"openrouter-events"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/alpha/realtime" {
			t.Errorf("path = %q, want /api/alpha/realtime", r.URL.Path)
		}
		if got := r.URL.Query().Get("model"); got != "openai/gpt-realtime-2.1:nitro" {
			t.Errorf("model query = %q", got)
		}
		if r.Header.Get("Authorization") != "Bearer or-key" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("HTTP-Referer") != "https://aico.link" || r.Header.Get("X-OpenRouter-Title") != "Aico Link" {
			t.Errorf("missing OpenRouter attribution headers: %+v", r.Header)
		}
		if !slices.Contains(websocket.Subprotocols(r), "openrouter-events") {
			t.Errorf("subprotocols = %v, want openrouter-events", websocket.Subprotocols(r))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		// Intentionally wait for the client's immediate session.update BEFORE
		// sending session.created (required by Gemini Live on OpenRouter).
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var update map[string]any
		if err := json.Unmarshal(body, &update); err != nil {
			t.Error(err)
			return
		}
		if update["type"] != "session.update" {
			t.Fatalf("first client frame = %#v, want session.update", update)
		}
		session, _ := update["session"].(map[string]any)
		if session["type"] != "realtime" || session["instructions"] != "Be helpful." {
			t.Errorf("session settings = %#v", session)
		}
		if _, hasTopVoice := session["voice"]; hasTopVoice {
			t.Errorf("top-level session.voice must never be sent: %#v", session)
		}
		modalities, _ := session["output_modalities"].([]any)
		if len(modalities) != 1 || modalities[0] != "audio" {
			t.Errorf("output_modalities = %#v", session["output_modalities"])
		}
		audio, _ := session["audio"].(map[string]any)
		input, _ := audio["input"].(map[string]any)
		output, _ := audio["output"].(map[string]any)
		if input["format"].(map[string]any)["rate"] != float64(24000) || output["format"].(map[string]any)["rate"] != float64(24000) {
			t.Errorf("audio formats = %#v", audio)
		}
		if input["turn_detection"].(map[string]any)["type"] != "server_vad" {
			t.Errorf("turn_detection = %#v", input["turn_detection"])
		}
		if input["transcription"].(map[string]any)["model"] != "gpt-transcribe" {
			t.Errorf("transcription = %#v", input["transcription"])
		}
		if _, hasVoice := output["voice"]; hasVoice {
			t.Errorf("empty cfg.Voice must be omitted so upstream uses its native default: %#v", output)
		}
		tools, _ := session["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("tools = %#v", session["tools"])
		}
		tool, _ := tools[0].(map[string]any)
		if tool["type"] != "function" || tool["name"] != "delegate" || tool["parameters"].(map[string]any)["type"] != "object" {
			t.Errorf("tool = %#v", tool)
		}

		write := func(v any) {
			if err := conn.WriteJSON(v); err != nil {
				t.Error(err)
			}
		}
		// Pre-ready frames must update IDs or be ignored without completing Open.
		write(map[string]any{"type": "openrouter.keepalive"})
		write(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_upstream"}})
		write(map[string]any{"type": "openrouter.session.started", "session_id": "or_sess_1"})
		write(map[string]any{"type": "openrouter.session.cost", "cost_dollars": 0.0012, "duration_ms": 500})
		write(map[string]any{"type": "error", "error": map[string]any{"code": "session_option_ignored", "param": "turn_detection", "message": "ignored"}})
		write(map[string]any{"type": "session.updated", "session": map[string]any{}})

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var event map[string]any
			if err := json.Unmarshal(raw, &event); err != nil {
				t.Error(err)
				return
			}
			switch event["type"] {
			case "input_audio_buffer.append":
				write(map[string]any{"type": "openrouter.keepalive"})
				write(map[string]any{"type": "conversation.item.input_audio_transcription.updated", "item_id": nil, "transcript": "open "})
				write(map[string]any{"type": "conversation.item.input_audio_transcription.updated", "item_id": nil, "transcript": "open maps"})
				write(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": nil, "transcript": "open maps"})
				write(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}})
				write(map[string]any{"type": "response.output_audio.delta", "delta": base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})})
				write(map[string]any{"type": "response.output_audio_transcript.done", "transcript": "Opening maps."})
				write(map[string]any{"type": "response.function_call_arguments.done", "call_id": "call_1", "name": "delegate", "arguments": `{"objective":"open maps"}`})
				write(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": "completed"}})
			case "response.cancel":
				// Idle cancel errors after the response ended must not terminate the session.
				write(map[string]any{"type": "error", "error": map[string]any{"code": "response_cancel_not_active", "message": "no active response"}})
				write(map[string]any{"type": "error", "error": map[string]any{"code": "unsupported_event", "message": "response.cancel unsupported"}})
			case "conversation.item.create":
				item, _ := event["item"].(map[string]any)
				if item["type"] != "function_call_output" || item["call_id"] != "call_1" {
					t.Errorf("unexpected item = %#v", item)
				}
			case "response.create":
				write(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_2"}})
				write(map[string]any{"type": "response.output_text.done", "text": "Maps is open."})
				write(map[string]any{"type": "openrouter.session.cost", "cost_dollars": 0.0045, "duration_ms": 2100})
				write(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_2", "status": "completed"}})
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conv, err := DefaultProviderRegistry().Open(ctx, ProviderOpenRouter, ProviderConfig{Endpoint: server.URL}, SessionConfig{
		APIKey:       "or-key",
		Model:        "openai/gpt-realtime-2.1:nitro",
		Instructions: "Be helpful.",
		Tools:        []Tool{{Name: "delegate"}},
	}, DeviceMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()

	info := conv.Info()
	if info.ID != "or_sess_1" || info.InputSampleRate != 24000 || info.OutputSampleRate != 24000 {
		t.Fatalf("session info = %+v", info)
	}
	if !info.Capabilities.CanInterruptResponse || !info.Capabilities.ExplicitToolContinuation || !info.Capabilities.SpeechStopExpectsResponse || !info.Capabilities.EmitsSpeechEvents {
		t.Fatalf("capabilities = %+v", info.Capabilities)
	}

	if err := conv.SendAudio(ctx, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}

	expectEvent := func(wantKind EventKind) Event {
		t.Helper()
		select {
		case ev := <-conv.Events():
			if ev.Kind != wantKind {
				t.Fatalf("event kind = %s, want %s (%+v)", ev.Kind, wantKind, ev)
			}
			return ev
		case err := <-conv.Errors():
			t.Fatalf("unexpected transport error waiting for %s: %v", wantKind, err)
			return Event{}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", wantKind)
			return Event{}
		}
	}

	if d1 := expectEvent(EventTranscriptDelta); d1.Role != "user" || d1.Text != "open " {
		t.Fatalf("delta 1 = %+v", d1)
	}
	if d2 := expectEvent(EventTranscriptDelta); d2.Role != "user" || d2.Text != "maps" {
		t.Fatalf("delta 2 = %+v", d2)
	}
	if uf := expectEvent(EventTranscriptFinal); uf.Role != "user" || uf.Text != "open maps" {
		t.Fatalf("user final = %+v", uf)
	}
	if started := expectEvent(EventResponseStarted); started.ResponseID != "resp_1" {
		t.Fatalf("started = %+v", started)
	}
	if audio := expectEvent(EventAudio); audio.ResponseID != "resp_1" || len(audio.PCM) != 4 {
		t.Fatalf("audio = %+v", audio)
	}
	if af := expectEvent(EventTranscriptFinal); af.Role != "assistant" || af.TextSource != "audio" || af.Text != "Opening maps." || af.ResponseID != "resp_1" {
		t.Fatalf("assistant audio transcript = %+v", af)
	}
	if tc := expectEvent(EventToolCall); tc.CallID != "call_1" || tc.Name != "delegate" || tc.ResponseID != "resp_1" {
		t.Fatalf("tool call = %+v", tc)
	}
	expectEvent(EventResponseDone)

	if err := conv.ResponseInterrupter.Interrupt(ctx, ResponseInterruption{}); err != nil {
		t.Fatal(err)
	}
	if err := conv.ToolResultSender.SendToolResult(ctx, "call_1", `{"status":"ok"}`); err != nil {
		t.Fatal(err)
	}
	if err := conv.ResponseContinuer.CreateResponse(ctx); err != nil {
		t.Fatal(err)
	}
	if started := expectEvent(EventResponseStarted); started.ResponseID != "resp_2" {
		t.Fatalf("started 2 = %+v", started)
	}
	if tf := expectEvent(EventTranscriptFinal); tf.Role != "assistant" || tf.TextSource != "text" || tf.Text != "Maps is open." || tf.ResponseID != "resp_2" {
		t.Fatalf("assistant text final = %+v", tf)
	}
	expectEvent(EventResponseDone)

	// Verify structured quota and rate-limit error status classification.
	for _, tc := range []struct {
		body       string
		wantStatus int
	}{
		{`{"type":"error","error":{"code":"insufficient_credits","message":"Add credits"}}`, 402},
		{`{"type":"error","error":{"code":"rate_limited","message":"Slow down"}}`, 429},
	} {
		err, ignored := parseOpenRouterErrorFrame([]byte(tc.body))
		if ignored || err == nil {
			t.Fatalf("expected error for %s", tc.body)
		}
		var statusErr interface{ HTTPStatusCode() int }
		if !errors.As(err, &statusErr) || statusErr.HTTPStatusCode() != tc.wantStatus {
			t.Fatalf("status(%s) = %v, want %d", tc.body, err, tc.wantStatus)
		}
	}
	closeErr := classifyOpenRouterTransportError(&websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: "rate_limited"})
	var statusErr interface{ HTTPStatusCode() int }
	if !errors.As(closeErr, &statusErr) || statusErr.HTTPStatusCode() != 429 {
		t.Fatalf("close 1008 rate_limited = %v, want HTTP status 429", closeErr)
	}
}

func TestOpenRouterAdaptiveTranscriptionFallback(t *testing.T) {
	for _, mode := range []string{"in_band_unpriced_option", "socket_close_client_frame_rejected"} {
		t.Run(mode, func(t *testing.T) {
			var dials, updates atomic.Int32
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dialNum := dials.Add(1)
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()

				readUpdate := func() (hasTranscription bool) {
					_, body, err := conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return false
					}
					updates.Add(1)
					var frame map[string]any
					if err := json.Unmarshal(body, &frame); err != nil {
						t.Error(err)
						return false
					}
					input, _ := frame["session"].(map[string]any)["audio"].(map[string]any)["input"].(map[string]any)
					_, ok := input["transcription"]
					return ok
				}

				hasTranscription := readUpdate()
				if dialNum == 1 && !hasTranscription {
					t.Errorf("first session.update unexpectedly omitted transcription")
					return
				}
				if mode == "in_band_unpriced_option" {
					_ = conn.WriteJSON(map[string]any{
						"type":  "error",
						"error": map[string]any{"code": "unpriced_option", "param": "session.audio.input.transcription", "message": "transcription not priced"},
					})
					if readUpdate() {
						t.Errorf("in-band retry still sent transcription")
						return
					}
					_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_inband"}})
				} else {
					if dialNum == 1 {
						_ = conn.WriteJSON(map[string]any{
							"type":  "error",
							"error": map[string]any{"code": "client_frame_rejected", "message": "Azure Voice Live rejected transcription"},
						})
						_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "client_frame_rejected"), time.Now().Add(time.Second))
						return
					}
					if hasTranscription {
						t.Errorf("redialed session.update still included transcription")
						return
					}
					_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "sess_redial"}})
				}
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			session, err := (OpenRouterProvider{Endpoint: server.URL}).Open(ctx, SessionConfig{
				APIKey: "or-key",
				Model:  DefaultOpenRouterRealtimeModel,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			wantDials := int32(1)
			wantID := "sess_inband"
			if mode == "socket_close_client_frame_rejected" {
				wantDials = 2
				wantID = "sess_redial"
			}
			if dials.Load() != wantDials || updates.Load() != 2 || session.Info().ID != wantID {
				t.Fatalf("dials=%d updates=%d id=%q, want dials=%d updates=2 id=%q", dials.Load(), updates.Load(), session.Info().ID, wantDials, wantID)
			}
		})
	}
}

func TestOpenRouterGeminiLiveCapabilitiesAndTextOnlyGuard(t *testing.T) {
	if _, err := (OpenRouterProvider{}).Open(context.Background(), SessionConfig{
		APIKey:         "or-key",
		Model:          "google/gemini-4-live",
		TextOutputOnly: true,
	}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("gemini TextOutputOnly err = %v, want %v", err, ErrUnsupportedCapability)
	}

	// Grok ignores TextOutputOnly and stays on audio output; GPT-Realtime switches to text.
	grokUpdate := buildOpenRouterGASessionUpdate(SessionConfig{TextOutputOnly: true}, resolveOpenRouterGAProfile("x-ai/grok-voice-1"), nil)
	if mods := grokUpdate["session"].(map[string]any)["output_modalities"].([]string); len(mods) != 1 || mods[0] != "audio" {
		t.Fatalf("grok output_modalities = %v, want [audio]", mods)
	}
	gptUpdate := buildOpenRouterGASessionUpdate(SessionConfig{TextOutputOnly: true}, resolveOpenRouterGAProfile("openai/gpt-realtime-2.1"), nil)
	if mods := gptUpdate["session"].(map[string]any)["output_modalities"].([]string); len(mods) != 1 || mods[0] != "text" {
		t.Fatalf("gpt-realtime output_modalities = %v, want [text]", mods)
	}

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var frame map[string]any
		if err := json.Unmarshal(body, &frame); err != nil {
			t.Error(err)
			return
		}
		session, _ := frame["session"].(map[string]any)
		if _, hasTopVoice := session["voice"]; hasTopVoice {
			t.Errorf("top-level session.voice sent: %#v", session)
		}
		output, _ := session["audio"].(map[string]any)["output"].(map[string]any)
		if output["voice"] != "Puck" {
			t.Errorf("audio.output.voice = %#v, want Puck", output["voice"])
		}
		_ = conn.WriteJSON(map[string]any{"type": "session.updated", "session": map[string]any{"id": "gem_1"}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conv, err := DefaultProviderRegistry().Open(ctx, ProviderOpenRouter, ProviderConfig{Endpoint: server.URL}, SessionConfig{
		APIKey: "or-key",
		Model:  "google/gemini-4-live",
		Voice:  "Puck",
	}, DeviceMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer conv.Close()

	caps := conv.Info().Capabilities
	if conv.ResponseInterrupter != nil || caps.CanInterruptResponse || caps.ExplicitToolContinuation || caps.EmitsSpeechEvents || !caps.ServerAuthoritativeInterruption {
		t.Fatalf("unexpected Gemini Live OpenRouter capabilities: %+v", caps)
	}
}

func TestOpenRouterGPTLiveSession(t *testing.T) {
	if !UsesClientDelegation(ProviderOpenRouter, "openai/gpt-live-1.2:nitro") || UsesClientDelegation(ProviderOpenRouter, DefaultOpenRouterRealtimeModel) {
		t.Fatal("UsesClientDelegation mismatch for OpenRouter models")
	}
	if _, err := (OpenRouterProvider{}).Open(context.Background(), SessionConfig{
		APIKey:      "or-key",
		Model:       "openai/gpt-live-1.2",
		ScreenVideo: true,
	}); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatalf("GPT-Live ScreenVideo err = %v, want %v", err, ErrUnsupportedCapability)
	}

	connected := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"openrouter-events"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/alpha/realtime" || r.URL.Query().Get("model") != "openai/gpt-live-1.2" {
			t.Errorf("unexpected GPT-Live request URL: %s", r.URL.String())
		}
		if !slices.Contains(websocket.Subprotocols(r), "openrouter-events") {
			t.Errorf("missing openrouter-events subprotocol: %v", websocket.Subprotocols(r))
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		connected <- conn
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	opened := make(chan *Conversation, 1)
	errs := make(chan error, 1)
	go func() {
		session, err := DefaultProviderRegistry().Open(ctx, ProviderOpenRouter, ProviderConfig{Endpoint: server.URL}, SessionConfig{
			APIKey:          "or-key",
			Model:           "openai/gpt-live-1.2",
			Voice:           "marin",
			Instructions:    "Keep answers brief.",
			InitialMessages: []DelegationMessage{{Role: "user", Content: "must not be sent in session.input"}},
		}, DeviceMediaConfig{})
		if err != nil {
			errs <- err
			return
		}
		opened <- session
	}()

	var conn *websocket.Conn
	select {
	case conn = <-connected:
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)

	read := func(kind string) map[string]any {
		t.Helper()
		for {
			var m map[string]any
			if err := conn.ReadJSON(&m); err != nil {
				t.Fatal(err)
			}
			if m["type"] == "session.input_audio.append" && kind != "session.start" && len(m["audio"].(string)) == 6400 {
				continue
			}
			if m["type"] != kind {
				t.Fatalf("want %s, got %v", kind, m["type"])
			}
			return m
		}
	}
	send := func(body string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	start := read("session.start")["session"].(map[string]any)
	if start["instructions"] != "Keep answers brief." || start["delegation"].(map[string]any)["type"] != "client" {
		t.Fatalf("unexpected session.start: %#v", start)
	}
	for _, forbidden := range []string{"model", "audio", "input", "tools", "voice"} {
		if _, exists := start[forbidden]; exists {
			t.Fatalf("OpenRouter GPT-Live session.start must not send %q: %#v", forbidden, start)
		}
	}

	send(`{"type":"openrouter.keepalive"}`)
	send(`{"type":"openrouter.session.started","session_id":"or_live_1"}`)
	send(`{"type":"session.started","session":{"id":"live_1","delegation":{"type":"client"}}}`)

	var conv *Conversation
	select {
	case conv = <-opened:
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conv.Close()

	if conv.Info().ID != "live_1" || conv.CommentarySender == nil || conv.ToolResultSender != nil || conv.ResponseInterrupter != nil {
		t.Fatalf("unexpected GPT-Live conversation: %+v", conv.Info())
	}

	send(`{"type":"openrouter.keepalive"}`)
	send(`{"type":"session.input_transcript.delta","delta":"book a ","start_ms":100,"end_ms":250}`)
	send(`{"type":"session.input_transcript.delta","delta":"table","start_ms":260,"end_ms":450}`)
	send(`{"type":"session.delegation.created","event_id":"evt_1","offset_ms":500,"delegation":{"id":"del_1","target":"client"}}`)
	send(`{"type":"openrouter.session.cost","cost_dollars":0.002,"duration_ms":900}`)

	var gotDelegation *Delegation
	for gotDelegation == nil {
		select {
		case ev := <-conv.Events():
			if ev.Error != nil {
				t.Fatalf("stream error: %v", ev.Error)
			}
			if ev.Kind == EventDelegationCreated {
				gotDelegation = ev.Delegation
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if gotDelegation.ID != "del_1" || gotDelegation.Objective != "book a table" || !gotDelegation.FromTranscript {
		t.Fatalf("delegation = %+v", gotDelegation)
	}

	ids, err := conv.CommentarySender.SendCommentary(ctx, "Table booked for 7pm.", "completed", "del_1")
	if err != nil {
		t.Fatal(err)
	}
	appendFrame := read("session.commentary.append")
	if appendFrame["delegation_id"] != "del_1" || appendFrame["content"] != "Table booked for 7pm." || len(ids) != 1 || appendFrame["event_id"] != ids[0] {
		t.Fatalf("commentary append = %#v", appendFrame)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- conv.Close() }()
	read("session.close")
	send(`{"type":"session.closed","reason":"close_requested"}`)
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
}

func TestOpenRouterRejectsNonConversationalAndDeferredModels(t *testing.T) {
	var dialed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialed.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	for _, model := range []string{
		"elevenlabs/scribe-v3-live",
		"elevenlabs/eleven-v3",
		"inworld/tts-1",
		"assemblyai/universal-streaming",
		"mistralai/voxtral-mini-transcribe-realtime-2602",
		"meta/muse-realtime-voice-1.0",
		"google/gemini-live-duplex-1:nitro",
	} {
		_, err := (OpenRouterProvider{Endpoint: server.URL}).Open(context.Background(), SessionConfig{
			APIKey: "or-key",
			Model:  model,
		})
		if !errors.Is(err, ErrUnsupportedCapability) {
			t.Fatalf("Open(%q) err = %v, want %v", model, err, ErrUnsupportedCapability)
		}
		if !strings.Contains(err.Error(), strings.TrimSpace(model)) {
			t.Fatalf("Open(%q) error should name the rejected model: %v", model, err)
		}
	}
	if dialed.Load() != 0 {
		t.Fatalf("rejected models must not dial upstream, got %d dials", dialed.Load())
	}
}
