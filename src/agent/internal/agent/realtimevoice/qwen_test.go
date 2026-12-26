package realtimevoice

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

func TestQwenLiveWorkspaceRouting(t *testing.T) {
	endpoint, err := (QwenProvider{WorkspaceID: "ws-123"}).endpoint()
	if err != nil || endpoint != "wss://ws-123.cn-beijing.maas.aliyuncs.com/api-ws/v1/live?model=qwen-audio-3.1-live" {
		t.Fatalf("workspace route = %q, %v", endpoint, err)
	}
	for _, p := range []QwenProvider{{}, {WorkspaceID: "ws.bad/example"}, {WorkspaceID: "ws", Region: "ap-southeast-1"}} {
		if _, err := p.endpoint(); err == nil {
			t.Fatalf("accepted invalid routing: %+v", p)
		}
	}
	endpoint, err = (QwenProvider{Endpoint: "wss://example.org/api-ws/v1/realtime?model=old&tenant=one"}).endpoint()
	u, parseErr := url.Parse(endpoint)
	if err != nil || parseErr != nil || u.Path != "/api-ws/v1/live" || u.Query().Get("tenant") != "one" || u.Query().Get("model") != qwenLiveService {
		t.Fatalf("gateway route = %q, %v", endpoint, err)
	}
}

func TestQwenLiveClientSession(t *testing.T) {
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.URL.Query().Get("model") != "qwen-audio-3.1-live" {
			t.Error("wrong credentials or service model")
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
		c, err := DefaultProviderRegistry().Open(ctx, ProviderQwen, ProviderConfig{Endpoint: "ws" + strings.TrimPrefix(server.URL, "http")}, SessionConfig{
			APIKey: "test", Instructions: "Use delegation.",
		}, DeviceMediaConfig{})
		if err != nil {
			errs <- err
			return
		}
		opened <- c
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
	send := func(body string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	silence := base64.StdEncoding.EncodeToString(make([]byte, 3200)) // 100 ms at 16 kHz
	read := func(kind string) map[string]any {
		t.Helper()
		for {
			var m map[string]any
			if err := conn.ReadJSON(&m); err != nil {
				t.Fatalf("want %s: %v", kind, err)
			}
			if kind != "session.update" && kind != "silence" && m["type"] == "session.input_audio.append" && m["audio"] == silence {
				continue
			}
			if kind == "silence" && m["type"] == "session.input_audio.append" && m["audio"] == silence {
				return m
			}
			if m["type"] != kind {
				t.Fatalf("want %s, got %v", kind, m)
			}
			return m
		}
	}
	send(`{"type":"session.created","session":{"id":"initial"}}`)
	update := read("session.update")
	session := update["session"].(map[string]any)
	if update["event_id"] == nil || session["model"] != "qwen-audio-4.0-realtime-preview" || session["voice"] != "zhixia" ||
		session["turn_detection"].(map[string]any)["type"] != "duplex" || session["delegation"].(map[string]any)["type"] != "client" ||
		session["tools"] != nil || session["instructions"] != "Use delegation." {
		t.Fatalf("unexpected session update: %v", update)
	}
	send(`{"type":"session.updated","session":{"id":"ready","delegation":{"type":"client"}}}`)
	var c *Conversation
	select {
	case c = <-opened:
	case err := <-errs:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer c.Close()
	info := c.Info()
	if info.ID != "ready" || info.ProviderInputAudioFormat.SampleRate != 16000 || info.ProviderOutputAudioFormat.SampleRate != 24000 ||
		c.TurnCommitter != nil || c.ResponseInterrupter != nil || c.ContextReplayer != nil || c.CommentarySender == nil {
		t.Fatalf("unexpected capabilities: %+v", info)
	}
	if err := c.SendAudio(ctx, []byte{1, 2}); err != nil || read("session.input_audio.append")["audio"] != "AQI=" {
		t.Fatalf("audio send: %v", err)
	}
	if err := c.TextSession.SendText(ctx, "stock?"); err != nil {
		t.Fatal(err)
	}
	if err := c.TextSession.CreateResponse(ctx); err != nil {
		t.Fatal(err)
	}
	if item := read("session.item.create")["item"].(map[string]any); item["role"] != "user" || item["content"].([]any)[0].(map[string]any)["text"] != "stock?" {
		t.Fatalf("unexpected text item: %v", item)
	}
	next := func(kind EventKind) Event {
		t.Helper()
		select {
		case event := <-c.Events():
			if event.Kind != kind {
				t.Fatalf("want %s, got %+v", kind, event)
			}
			return event
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", kind, ctx.Err())
			return Event{}
		}
	}
	const delegated = `{"type":"session.delegation.created","event_id":"e1","delegation_id":"d1","task_id":"different","summary":"Check stock","context":{"messages":[{"role":"user","content":"umbrellas"}]}}`
	send(delegated)
	send(delegated)
	if d := next(EventDelegationCreated).Delegation; d.ID != "d1" || d.Objective != "Check stock" || d.Context[0].Content != "umbrellas" {
		t.Fatalf("unexpected delegation: %+v", d)
	}
	send(`{"type":"session.delegation.created","event_id":"e2","delegation_id":"d1","supplements":[{"summary":"black ones"}]}`)
	if d := next(EventDelegationCreated).Delegation; !d.Supplement || d.Objective != "black ones" {
		t.Fatalf("missing supplement: %+v", d)
	}
	for _, tc := range []struct{ status, id, kind string }{
		{"in_progress", "d1", "session.thinking.append"},
		{"completed", "d1", "session.commentary.append"},
		{"failed", "d2", "session.commentary.append"},
		{"completed", "", "session.commentary.append"},
	} {
		ids, err := c.CommentarySender.SendCommentary(ctx, "update", tc.status, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		msg := read(tc.kind)
		id, _ := msg["delegation_id"].(string)
		if id != tc.id || msg["content"] != "update" || msg["status"] != nil || (msg["error"] != nil) != (tc.status == "failed") {
			t.Fatalf("unexpected %s: %v", tc.kind, msg)
		}
		// Receipts are not replies. Only a subsequent caption can create a
		// visible assistant message.
		send(`{"type":"` + tc.kind + `ed","client_event_id":"` + msg["event_id"].(string) + `","start_ms":123.5,"end_ms":123.5}`)
		if tc.status != "in_progress" {
			if got := next(EventCommentaryAccepted); len(ids) != 1 || got.ItemID != ids[0] {
				t.Fatalf("receipt %q does not match writes %v", got.ItemID, ids)
			}
		}
		if tc.status == "completed" && tc.id == "d1" {
			// Without capture, the duplex service still needs the audio
			// timeline to advance. Don't substitute a user turn or response.create.
			read("silence")
			read("silence")
			send(`{"type":"session.output_transcript.delta","delta":"Seven left.","start_ms":400,"end_ms":750}`)
			send(`{"type":"session.output_audio.delta","delta":"AQI="}`)
			report := next(EventResponseStarted).ResponseID
			next(EventTranscriptDelta)
			next(EventAudio)
			if e := next(EventTranscriptFinal); e.ResponseID != report || e.Text != "Seven left." {
				t.Fatalf("spoken result = %+v", e)
			}
			next(EventResponseDone)
		}
	}
	// The service closes a delegation it waited on too long and rejects the
	// next update. The session survives and the result goes out unbound.
	const closed = `{"type":"error","error":{"message":"This delegation is closed and cannot accept further replies or updates."}}`
	send(`{"type":"session.delegation.created","event_id":"e3","delegation_id":"slow","summary":"Long search"}`)
	next(EventDelegationCreated)
	sendSlow := func(status string) []string {
		t.Helper()
		ids, err := c.CommentarySender.SendCommentary(ctx, "found it", status, "slow")
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	unbound := func(ids []string) {
		t.Helper()
		msg := read("session.commentary.append")
		if msg["delegation_id"] != nil || msg["error"] != nil || msg["content"] != "found it" {
			t.Fatalf("resent result = %v", msg)
		}
		send(`{"type":"session.commentary.appended","client_event_id":"` + msg["event_id"].(string) + `"}`)
		if got := next(EventCommentaryAccepted); len(ids) != 1 || got.ItemID != ids[0] {
			t.Fatalf("receipt %q does not match writes %v", got.ItemID, ids)
		}
	}
	sendSlow("in_progress")
	ids := sendSlow("completed")
	read("session.thinking.append")
	if msg := read("session.commentary.append"); msg["delegation_id"] != "slow" {
		t.Fatalf("first attempt = %v", msg)
	}
	send(closed) // rejects the progress, which is dropped
	send(closed) // rejects the result, which is resent
	unbound(ids)
	// Once known to be closed, the delegation isn't tried again.
	if ids := sendSlow("in_progress"); ids != nil {
		t.Fatalf("progress sent to a closed delegation: %v", ids)
	}
	unbound(sendSlow("completed"))
	unbound(sendSlow("failed")) // an error field needs a delegation

	send(`{"type":"session.input_transcript.delta","delta":"what "}`)
	send(`{"type":"session.input_transcript.delta","delta":"time?"}`)
	next(EventTranscriptDelta)
	next(EventTranscriptDelta)
	const call = `{"type":"session.event","event":{"type":"response.output_item.added","item":{"type":"function_call","name":"clock","call_id":"c1","arguments":"{}","status":"completed"}}}`
	send(call) // unsolicited foreground calls must not create a response
	send(`{"type":"session.output_transcript.delta","delta":"It's "}`)
	if e := next(EventTranscriptFinal); e.Text != "what time?" || e.Role != "user" {
		t.Fatalf("user transcript = %+v", e)
	}
	response := next(EventResponseStarted).ResponseID
	if c.ToolResultSender != nil {
		t.Fatal("Qwen must not advertise foreground tools")
	}
	send(`{"type":"session.output_audio.delta","delta":"AQI="}`)
	send(`{"type":"session.output_transcript.delta","delta":"noon."}`)
	next(EventTranscriptDelta)
	if e := next(EventAudio); string(e.PCM) != "\x01\x02" {
		t.Fatalf("audio = %+v", e)
	}
	next(EventTranscriptDelta)
	if e := next(EventTranscriptFinal); e.Text != "It's noon." || e.Role != "assistant" || e.ResponseID != response {
		t.Fatalf("assistant transcript = %+v", e)
	}
	next(EventResponseDone)
	go func() { errs <- c.Close() }()
	read("session.close")
	send(`{"type":"session.closed","reason":"close_requested"}`)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

func TestQwenClosedDelegationMatching(t *testing.T) {
	for _, tc := range []struct {
		fields  string
		matched bool
	}{
		{`"client_event_id":"e2",`, true},
		{`"delegation_id":"d2",`, true},
		{`"client_event_id":"unknown",`, false},
		{`"client_event_id":"e2","delegation_id":"d1",`, false},
		{"", false},
	} {
		s := &qwenSession{unacked: []qwenUpdate{
			{eventID: "e1", delegationID: "d1", status: "in_progress"},
			{eventID: "e2", delegationID: "d2", status: "in_progress"},
		}}
		events := s.translate([]byte(`{"type":"error",` + tc.fields + `"error":{"message":"This delegation is closed"}}`))
		if tc.matched {
			if len(events) != 0 || len(s.unacked) != 1 || s.unacked[0].eventID != "e1" || !s.expired["d2"] || s.expired["d1"] {
				t.Fatalf("%s: wrong delegation closed: %v, pending %v", tc.fields, s.expired, s.unacked)
			}
		} else if len(events) != 1 || events[0].Kind != EventError || len(s.unacked) != 2 || len(s.expired) != 0 {
			t.Fatalf("%s: unmatched rejection changed pending updates or hid the error", tc.fields)
		}
	}
}

func TestQwenLiveDuplexTranscriptOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &qwenSession{duplexSession: &duplexSession{
			jsonWebSocketTransport: &jsonWebSocketTransport{events: make(chan Event)},
			output:                 make(chan Event, 64),
			stop:                   make(chan struct{}),
		}}
		go s.forwardTurns()
		defer close(s.stop)
		send := func(frame string) {
			t.Helper()
			for _, e := range s.translate([]byte(frame)) {
				s.events <- e
			}
			synctest.Wait()
		}
		next := func(kind EventKind) Event {
			t.Helper()
			select {
			case e := <-s.output:
				if e.Kind != kind {
					t.Fatalf("want %s, got %+v", kind, e)
				}
				return e
			default:
				t.Fatalf("missing %s", kind)
				return Event{}
			}
		}
		const silence = `{"type":"session.output_audio.delta","delta":"AAAAAA=="}`
		send(silence)
		send(`{"type":"session.input_transcript.delta","delta":"question","start_ms":1000,"end_ms":1400}`)
		next(EventTranscriptDelta)
		// Real audio can start before the first caption. The user's pending
		// transcript must appear before assistant text opens a draft.
		send(`{"type":"session.output_audio.delta","delta":"AQI="}`)
		first := next(EventResponseStarted).ResponseID
		next(EventAudio)
		send(`{"type":"session.output_transcript.delta","delta":"answer","start_ms":1500,"end_ms":1900}`)
		if e := next(EventTranscriptFinal); e.Role != "user" || e.Text != "question" {
			t.Fatalf("input = %+v", e)
		}
		next(EventTranscriptDelta)
		// The duplex downlink keeps sending PCM throughout the pause.
		for range 2 {
			time.Sleep(500 * time.Millisecond)
			send(silence)
		}
		next(EventAudio)
		if e := next(EventTranscriptFinal); e.Text != "answer" || e.ResponseID != first {
			t.Fatalf("reply = %+v", e)
		}
		next(EventResponseDone)
		// A late ASR fragment whose audio predates the reply gets an anchor,
		// but a later interruption must not move above the reply.
		send(`{"type":"session.output_transcript.delta","delta":"second answer","start_ms":4200,"end_ms":4300}`)
		second := next(EventResponseStarted).ResponseID
		if second == first {
			t.Fatal("a later answer reused the previous draft")
		}
		next(EventTranscriptDelta)
		send(`{"type":"session.input_transcript.delta","delta":"second question","start_ms":3700,"end_ms":4000}`)
		next(EventTranscriptDelta)
		send(`{"type":"session.input_transcript.delta","delta":"follow-up","start_ms":5300,"end_ms":5500}`)
		if e := next(EventTranscriptFinal); e.Text != "second question" || e.ResponseID != second {
			t.Fatalf("late input = %+v", e)
		}
		next(EventTranscriptDelta)
		send(`{"type":"session.output_transcript.delta","delta":"third answer","start_ms":5700,"end_ms":5900}`)
		if e := next(EventTranscriptFinal); e.Text != "second answer" {
			t.Fatalf("combined answers: %+v", e)
		}
		next(EventResponseDone)
		if e := next(EventTranscriptFinal); e.Text != "follow-up" || e.ResponseID != "" {
			t.Fatalf("misplaced follow-up: %+v", e)
		}
		next(EventResponseStarted)
		next(EventTranscriptDelta)
	})
}
