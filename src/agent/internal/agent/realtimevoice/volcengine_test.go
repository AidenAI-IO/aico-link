package realtimevoice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestVolcengineSeedRealtimeSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	frames := make(chan map[string]any, 16)
	peer := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Authorization") != "" || r.URL.RequestURI() != "/seed" {
			t.Error("expected Seed API key authentication and the unmodified endpoint")
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var frame map[string]any
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			frames <- frame
			switch frame["type"] {
			case "session.create":
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.created","session":{"id":"dialog"}}`)); err != nil {
					t.Error(err)
					return
				}
				peer <- conn
			case "session.close":
				_ = conn.WriteJSON(map[string]string{"type": "session.closed"})
			}
		}
	}))
	defer server.Close()
	s, err := DefaultProviderRegistry().Open(ctx, "volcengine", ProviderConfig{
		Endpoint: "ws" + strings.TrimPrefix(server.URL, "http") + "/seed",
	}, SessionConfig{
		APIKey: "test-key", Instructions: "Be concise.",
		Tools: []Tool{{Name: "clock", Parameters: json.RawMessage(`{"type":"object"}`)}, {Name: SeedDelayTestTool}},
	}, DeviceMediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	info := s.Info()
	if info.ID != "dialog" || info.InputSampleRate != 16000 || info.OutputSampleRate != 24000 ||
		s.TextSession != nil || s.ResponseContinuer != nil || !info.Capabilities.InputTranscriptDisplayOnly ||
		!info.Capabilities.CanSendNotification || s.NotificationSender == nil {
		t.Fatalf("unexpected negotiated session: %+v", info)
	}
	conn := <-peer
	read := func(kind string) map[string]any {
		t.Helper()
		select {
		case frame := <-frames:
			if frame["type"] != kind {
				t.Fatalf("want %s, got %v", kind, frame)
			}
			return frame
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", kind)
			return nil
		}
	}
	send := func(frame string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	next := func(kind EventKind) Event {
		t.Helper()
		select {
		case event := <-s.Events():
			if event.Kind != kind {
				t.Fatalf("want %s, got %+v", kind, event)
			}
			return event
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", kind)
			return Event{}
		}
	}
	settings := read("session.create")["session"].(map[string]any)
	audio := settings["audio"].(map[string]any)
	input := audio["input"].(map[string]any)["format"].(map[string]any)
	output := audio["output"].(map[string]any)
	format := output["format"].(map[string]any)
	tool := settings["tools"].([]any)[0].(map[string]any)
	if settings["model"] != "1.3.0.0" || settings["instructions"] != "Be concise." ||
		input["type"] != "pcm" || input["rate"] != 16000.0 || format["type"] != "pcm_s16le" || format["rate"] != 24000.0 ||
		output["voice"] != DefaultSeedRealtimeVoice || tool["type"] != "function" || tool["name"] != "clock" || tool["parameters"] == nil {
		t.Fatalf("invalid session settings: %v", settings)
	}
	// A gap before capture starts must not time out the provider.
	read("input_audio_mute.commit")
	if err := s.ContextReplayer.ReplayContext(ctx, []ContextItem{
		{Type: "message", Role: "user", Content: "What time?"},
		{Type: "function_call_output", CallID: "old", Output: "noon"},
		{Type: "message", Role: "assistant", Content: "Noon."},
		{Type: "message", Role: "user", Content: "unanswered"},
		{Type: "message", Role: "user", ReplayReference: true, Content: "<state>elapsed: 5m</state>"},
	}); err != nil {
		t.Fatal(err)
	}
	pair := read("conversation.item.create")["items"].([]any)
	if len(pair) != 4 || pair[0].(map[string]any)["role"] != "user" || pair[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("expected completed history and a reference pair: %v", pair)
	}
	reply := pair[1].(map[string]any)["content"].([]any)[0].(map[string]any)
	if reply["type"] != "input_text" || reply["text"] != "Noon." {
		t.Fatalf("Seed silently drops assistant history without input_text: %v", reply)
	}
	checkReference := func(items []any, want string) {
		t.Helper()
		if len(items) != 2 || items[0].(map[string]any)["role"] != "user" || items[1].(map[string]any)["role"] != "assistant" {
			t.Fatalf("unpaired reference: %v", items)
		}
		if text := items[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]; text != want {
			t.Fatalf("reference = %v, want %q", text, want)
		}
	}
	checkReference(pair[2:], "<state>elapsed: 5m</state>")
	notice := ContextItem{Type: "message", Role: "user", ReplayReference: true, Content: "<notice>Report ready</notice>"}
	clock := ContextItem{Type: "message", Role: "user", ReplayReference: true, Content: "<state>elapsed: 1m</state>"}
	if err := s.ContextReplayer.ReplayContext(ctx, []ContextItem{notice, clock}); err != nil {
		t.Fatal(err)
	}
	checkReference(read("conversation.item.create")["items"].([]any), notice.Content+"\n\n"+clock.Content)
	if err := s.ContextReplayer.ReplayContext(ctx, []ContextItem{
		{Type: "message", Role: "user", Content: "unanswered"},
		notice, {Type: "message", Role: "assistant", Content: "Your report is ready."}, clock,
	}); err != nil {
		t.Fatal(err)
	}
	report := read("conversation.item.create")["items"].([]any)
	checkReference(report[:2], notice.Content)
	if text := report[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]; text != "Your report is ready." {
		t.Fatalf("lost spoken task report: %v", report)
	}
	checkReference(report[2:], clock.Content)
	if err := s.ContextReplayer.ReplayContext(ctx, []ContextItem{
		{Type: "message", Role: "user", ReplayReference: true, Content: "<earlier_conversation>Old topic</earlier_conversation>"},
		{Type: "message", Role: "user", ReplayReference: true, Content: "<state>elapsed: 2h</state>"},
	}); err != nil {
		t.Fatal(err)
	}
	checkReference(read("conversation.item.create")["items"].([]any), "<earlier_conversation>Old topic</earlier_conversation>\n\n<state>elapsed: 2h</state>")
	// Direct synthesis can end without response.done (first greeting).
	// A late interruption still stops playback without a second terminal.
	for _, text := range []string{"First notice.", "Second notice."} {
		if err := s.NotificationSender.SendNotification(ctx, text); err != nil {
			t.Fatal(err)
		}
		if frame := read("speech_text_buffer.commit"); frame["text"] != text {
			t.Fatalf("expected verbatim speech, got %v", frame)
		}
		send(`{"type":"response.created","question_id":"q"}`)
		send(`{"type":"response.output_audio.started","tts_type":"chat_tts_text","response_id":"tts"}`)
		send(`{"type":"response.output_audio.delta","response_id":"tts","delta":"AQI="}`)
		send(`{"type":"response.output_audio.done","response_id":"tts"}`)
		next(EventResponseStarted)
		next(EventAudio)
		next(EventResponseDone)
		if text == "First notice." {
			send(`{"type":"response.canceled"}`)
			next(EventInterruption)
		}
		send(`{"type":"response.done","response":{"usage":{"total_tokens":1}}}`)
	}
	pcm := bytes.Repeat([]byte{1, 2, 3, 4}, 325)
	for _, chunk := range [][]byte{pcm[:88], pcm[88:]} {
		if err := s.SendAudio(ctx, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.TurnCommitter.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	read("input_audio_unmute.commit")
	for _, want := range [][]byte{pcm[:640], pcm[640:1280], pcm[1280:]} {
		if got := read("input_audio_buffer.append")["audio"]; got != base64.StdEncoding.EncodeToString(want) {
			t.Fatal("upload lost or reordered PCM")
		}
	}
	read("input_audio_buffer.commit")
	send(`{"type":"response.created","response_id":"first"}`)
	next(EventResponseStarted)
	send(`{"type":"conversation.item.input_audio_transcription.started"}`)
	send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"q","text":"hello"}`)
	if e := next(EventTranscriptFinal); e.Role != "user" || e.Text != "hello" || e.ItemID != "q" {
		t.Fatalf("transcription: %+v", e)
	}
	send(`{"type":"response.output_audio.delta","delta":"AQIDBA=="}`)
	if e := next(EventAudio); e.ResponseID != "first" || !bytes.Equal(e.PCM, pcm[:4]) {
		t.Fatalf("audio: %+v", e)
	}
	if err := s.ResponseInterrupter.Interrupt(ctx, ResponseInterruption{}); err != nil {
		t.Fatal(err)
	}
	read("response.cancel")
	send(`{"type":"response.canceled","response_id":"first"}`)
	next(EventInterruption)
	next(EventResponseCancelled)
	send(`{"type":"response.output_audio.delta","delta":"AQI="}`)
	send(`{"type":"response.created","response_id":"second"}`)
	next(EventResponseStarted)
	send(`{"type":"response.output_audio.delta","response_id":"first","delta":"AQI="}`)
	send(`{"type":"response.function_call_arguments.done","items":[{"call_id":"a","name":"clock","arguments":"{}"},{"call_id":"b","name":"clock","arguments":"{}"}]}`)
	for _, id := range []string{"a", "b"} {
		if e := next(EventToolCall); e.ResponseID != "second" || e.CallID != id || e.Name != "clock" || e.Arguments != "{}" {
			t.Fatalf("tool call: %+v", e)
		}
	}
	for _, id := range []string{"b", "a"} {
		if err := s.ToolResultSender.SendToolResult(ctx, id, "result "+id); err != nil {
			t.Fatal(err)
		}
	}
	results := read("conversation.item.create")["items"].([]any)
	if len(results) != 2 {
		t.Fatalf("expected a single batch of two results: %v", results)
	}
	for i, id := range []string{"a", "b"} {
		item := results[i].(map[string]any)
		content := item["content"].([]any)[0].(map[string]any)
		if item["call_id"] != id || item["role"] != "tool" || content["type"] != "input_text" || content["text"] != "result "+id {
			t.Fatalf("tool result: %v", item)
		}
	}
	send(`{"type":"response.output_text.delta","delta":"Noon"}`)
	send(`{"type":"response.output_text.done","text":"Noon."}`)
	send(`{"type":"response.output_audio.done"}`)
	send(`{"type":"response.done","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`)
	if next(EventTranscriptDelta).Text != "Noon" || next(EventTranscriptFinal).Text != "Noon." {
		t.Fatal("incorrect assistant transcript")
	}
	if e := next(EventResponseDone); e.ResponseID != "second" || e.Usage.TotalTokens != 5 {
		t.Fatalf("response terminal: %+v", e)
	}

	// Reproduce Seed's anonymous response cancellation. A later interruption
	// must not remove the original call ID or leave it waiting on its sibling.
	send(`{"type":"response.created"}`)
	next(EventResponseStarted)
	send(`{"type":"response.function_call_arguments.done","items":[{"call_id":"slow","name":"test_delay_20s","arguments":"{}"},{"call_id":"other","name":"clock","arguments":"{}"}]}`)
	if !next(EventToolCall).SessionScopedTool || next(EventToolCall).SessionScopedTool {
		t.Fatal("only the delay probe should survive interruption")
	}
	for range 2 {
		send(`{"type":"response.canceled"}`)
		next(EventInterruption)
		next(EventResponseCancelled)
		send(`{"type":"response.created"}`)
		next(EventResponseStarted)
	}
	if err := s.ToolResultSender.SendToolResult(ctx, "other", "stale"); err != nil {
		t.Fatal(err)
	}
	if err := s.ToolResultSender.SendToolResult(ctx, "slow", "1234"); err != nil {
		t.Fatal(err)
	}
	late := read("conversation.item.create")
	items := late["items"].([]any)
	if late["event_id"] == "" || len(items) != 2 {
		t.Fatalf("unexpected delayed batch: %v", late)
	}
	for i, id := range []string{"slow", "other"} {
		item := items[i].(map[string]any)
		text := item["content"].([]any)[0].(map[string]any)["text"]
		if item["call_id"] != id || (i == 0 && text != "1234") || (i == 1 && text != `{"error":"interrupted"}`) {
			t.Fatalf("incorrect delayed result: %v", item)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	read("session.close")
}

func TestSeedRealtimeErrors(t *testing.T) {
	s := &seedSession{speaking: true}
	for _, frame := range []string{`{`, `{"type":"response.output_audio.delta","delta":"??"}`, `{"type":"error","error":{"code":400,"message":"invalid session"}}`} {
		if events := s.translate([]byte(frame)); len(events) != 1 || events[0].Kind != EventError || events[0].Error == nil {
			t.Fatalf("expected error for %s, got %+v", frame, events)
		}
	}
}
