package realtimevoice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

func TestOpenAILiveSession(t *testing.T) {
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/live/sessions" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong Live endpoint or authorization")
		}
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		connected <- conn
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	opened := make(chan *Conversation, 1)
	errs := make(chan error, 1)
	go func() {
		session, err := DefaultProviderRegistry().Open(ctx, "openai", ProviderConfig{Endpoint: server.URL + "/v1/realtime?model=old"}, SessionConfig{
			APIKey: "test", Instructions: "Be concise.",
			InitialMessages: []DelegationMessage{{Role: "user", Content: "old question"}, {Role: "assistant", Content: "old answer"}},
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
				continue // 100 ms of 24 kHz silence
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
	audio := start["audio"].(map[string]any)
	if start["model"] != "gpt-live-1.1" || start["instructions"] != "Be concise." || start["tools"] != nil ||
		start["delegation"].(map[string]any)["type"] != "client" || audio["format"].(map[string]any)["rate"] != float64(24000) ||
		audio["output"].(map[string]any)["voice"] != "marin" || len(start["input"].([]any)) != 2 {
		t.Fatalf("session.start: %+v", start)
	}
	send(`{"type":"session.started","session":{"id":"live_1","delegation":{"type":"client"}}}`)
	var c *Conversation
	select {
	case c = <-opened:
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer c.Close()
	if c.Info().ID != "live_1" || c.Info().InputSampleRate != 24000 || c.Info().OutputSampleRate != 24000 ||
		c.VideoSender != nil || c.Info().Capabilities.CanSendVideo || c.CommentarySender == nil || c.TextSession == nil || c.ToolResultSender != nil || c.ResponseInterrupter != nil || c.TurnCommitter != nil {
		t.Fatalf("unexpected Live session: %+v", c.Info())
	}
	if err := c.SendAudio(ctx, []byte{1, 2}); err != nil || read("session.input_audio.append")["audio"] != "AQI=" {
		t.Fatalf("send audio: %v", err)
	}
	send(`{"type":"session.input_transcript.delta","delta":"check ","start_ms":200,"end_ms":380}`)
	send(`{"type":"session.delegation.created","offset_ms":800,"delegation":{"id":"other","target":"responses"}}`)
	const delegated = `{"type":"session.delegation.created","event_id":"evt","offset_ms":800,"delegation":{"id":"del_1","target":"client"}}`
	send(delegated)
	send(delegated)
	send(`{"type":"session.input_transcript.delta","delta":"inventory","start_ms":400,"end_ms":780}`)
	send(`{"type":"session.output_audio.delta","delta":"AQI="}`)
	send(`{"type":"session.output_transcript.delta","delta":"Checking.","start_ms":900,"end_ms":1100}`)
	var heard bool
	nextDelegation := func() *Delegation {
		t.Helper()
		for {
			select {
			case e, ok := <-c.Events():
				if !ok || e.Error != nil {
					t.Fatalf("Live stream error: %v", e.Error)
				}
				if e.Kind == EventAudio && string(e.PCM) == "\x01\x02" {
					heard = true
				}
				if e.Kind == EventDelegationCreated {
					return e.Delegation
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	if d := nextDelegation(); !heard || !d.FromTranscript || d.ID != "del_1" || d.Objective != "check inventory" || len(d.Context) != 3 || d.Context[1].Content != "old answer" {
		t.Fatalf("bad delegation context: %+v", d)
	}
	for _, tc := range []struct{ status, id, kind string }{
		{"in_progress", "del_1", "session.thinking.append"},
		{"completed", "del_1", "session.commentary.append"},
		{"failed", "", "session.commentary.append"},
	} {
		ids, err := c.CommentarySender.SendCommentary(ctx, "result", tc.status, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		m := read(tc.kind)
		id, present := m["delegation_id"]
		if !present || (tc.id == "" && id != nil) || (tc.id != "" && id != tc.id) || m["content"] != "result" || len(ids) != 1 || m["event_id"] != ids[0] || m["status"] != nil || m["error"] != nil {
			t.Fatalf("invalid append: %v", m)
		}
	}
	if err := c.TextSession.SendText(ctx, "Change to Friday"); err != nil {
		t.Fatal(err)
	}
	if m := read("session.thinking.append"); m["delegation_id"] != nil || !strings.Contains(m["content"].(string), "Change to Friday") {
		t.Fatalf("typed message: %v", m)
	}
	send(`{"type":"session.delegation.created","offset_ms":1500,"delegation":{"id":"del_2","target":"client"}}`)
	if d := nextDelegation(); d.ID != "del_2" || d.Objective != "Change to Friday" {
		t.Fatalf("typed delegation: %+v", d)
	}
	go func() { errs <- c.Close() }()
	read("session.close")
	send(`{"type":"session.closed","reason":"close_requested"}`)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

func TestOpenAILiveDelegationRequiresFreshCallerInput(t *testing.T) {
	timeline := liveTranscript{initial: []DelegationMessage{{Role: "user", Content: "do not replay"}}}
	request := func(offset int) pendingLiveDelegation {
		return timeline.pending(Event{AudioStartMS: offset, Delegation: &Delegation{}})
	}
	check := func(p pendingLiveDelegation, want string) {
		t.Helper()
		timeline.bind(p)
		if got := p.event.Delegation.Objective; got != want {
			t.Fatalf("objective = %q, want %q", got, want)
		}
	}
	check(request(100), "")
	timeline.record(Event{Role: "user", Text: "open ", AudioStartMS: 200, AudioEndMS: 400})
	timeline.record(Event{Role: "assistant", Text: "OK", AudioStartMS: 300, AudioEndMS: 500})
	first := request(800)
	timeline.record(Event{Role: "user", Text: "maps", AudioStartMS: 500, AudioEndMS: 750})
	timeline.record(Event{Role: "user", Text: "stop", AudioStartMS: 950, AudioEndMS: 1100})
	second := request(1200)
	timeline.typed++
	timeline.append(liveFragment{role: "user", text: "next", typed: timeline.typed})
	check(first, "open maps")
	if !first.event.Delegation.CallerPartial {
		t.Fatal("trailing continuation fragment in same turn must mark CallerPartial")
	}
	check(second, "stop")
	typed := request(1300)
	check(typed, "next")
	if typed.event.Delegation.CallerPartial {
		t.Fatal("typed command must not be marked CallerPartial")
	}
	check(request(1400), "")

	// A caption arriving after an empty delegation expired is history only.
	timeline.record(Event{Role: "user", Text: "send it", AudioStartMS: 1350, AudioEndMS: 1390})
	check(request(1200), "") // Out-of-order offsets cannot reopen the interval.
	later := request(1800)
	check(later, "")
	history := later.event.Delegation.Context
	if history[len(history)-1].Content != "send it" {
		t.Fatalf("late caption lost from history: %+v", history)
	}
	timeline.record(Event{Role: "user", Text: "don't ", AudioStartMS: 1750, AudioEndMS: 1800})
	timeline.record(Event{Role: "user", Text: "open maps", AudioStartMS: 1850, AudioEndMS: 2100})
	truncated := request(2200)
	check(truncated, "open maps")
	if !truncated.event.Delegation.CallerPartial {
		t.Fatal("mid-utterance bound fragment after skipped prefix must mark CallerPartial")
	}
	// A later clean turn after a full silence gap stays complete (non-partial).
	timeline.record(Event{Role: "user", Text: "go home", AudioStartMS: 3200, AudioEndMS: 3500})
	complete := request(3600)
	check(complete, "go home")
	if complete.event.Delegation.CallerPartial {
		t.Fatal("clean standalone turn must not be marked CallerPartial")
	}
}

func TestOpenAILiveAppendPreservesLongMultilingualResult(t *testing.T) {
	text := strings.Repeat("Check this. 你好，世界。🌷", 140)
	var combined strings.Builder
	for rest := text; rest != ""; {
		part, next := liveAppendChunk(rest)
		if len(part) == 0 || len(part) > 500 || !utf8.ValidString(part) {
			t.Fatalf("invalid append length or encoding: %d", len(part))
		}
		combined.WriteString(part)
		rest = next
	}
	if combined.String() != text {
		t.Fatal("lost part of the result")
	}
}

func TestTextOutputOnlyRequestsTextModality(t *testing.T) {
	cfg := SessionConfig{TextOutputOnly: true}
	for name, update := range map[string]any{"qwen": qwenLiveProfiles[DefaultQwenLiveModel].sessionUpdate(cfg), "xai": buildXAISessionUpdate(cfg, "grok")} {
		body, err := json.Marshal(update)
		if err != nil || !strings.Contains(string(body), `odalities":["text"]`) {
			t.Errorf("%s: text-only session still requests audio output: %s, %v", name, body, err)
		}
	}
}
