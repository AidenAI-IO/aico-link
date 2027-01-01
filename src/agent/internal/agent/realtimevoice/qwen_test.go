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
	profile, err := (QwenProvider{}).profile("")
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := (QwenProvider{WorkspaceID: "ws-123"}).endpoint(profile)
	if err != nil || endpoint != "wss://ws-123.cn-beijing.maas.aliyuncs.com/api-ws/v1/live?model=qwen-audio-4-live" {
		t.Fatalf("workspace route = %q, %v", endpoint, err)
	}
	for _, p := range []QwenProvider{{}, {WorkspaceID: "ws.bad/example"}, {WorkspaceID: "ws", Region: "ap-southeast-1"}} {
		if _, err := p.endpoint(profile); err == nil {
			t.Fatalf("accepted invalid routing: %+v", p)
		}
	}
	endpoint, err = (QwenProvider{Endpoint: "wss://example.org/api-ws/v1/realtime?model=old&tenant=one"}).endpoint(profile)
	u, parseErr := url.Parse(endpoint)
	if err != nil || parseErr != nil || u.Path != "/api-ws/v1/live" || u.Query().Get("tenant") != "one" || u.Query().Get("model") != qwenLive4Service {
		t.Fatalf("gateway route = %q, %v", endpoint, err)
	}
	if _, err := (QwenProvider{WorkspaceID: "ws-123"}).profile("unknown"); err == nil {
		t.Fatal("unknown model silently selected a service")
	}
	custom, err := (QwenProvider{Endpoint: "wss://example.org/live"}).profile(" custom ")
	if err != nil || custom.foreground != "custom" || custom.service != qwenLive31Service || custom.duplex || custom.operationIDs {
		t.Fatalf("gateway model = %+v, %v", custom, err)
	}
}

// Each service rejects the other's foreground model.
func TestQwenLiveServiceMatchesForegroundModel(t *testing.T) {
	for _, tc := range []struct {
		model, service, foreground string
		duplex                     bool
	}{
		{"", "qwen-audio-4-live", "beta", true},
		{" qwen-audio-4-live ", "qwen-audio-4-live", "beta", true},
		{"qwen-audio-4.0-realtime-preview", "qwen-audio-3.1-live", "qwen-audio-4.0-realtime-preview", true},
		{"qwen-audio-3.1-realtime-flash", "qwen-audio-3.1-live", "qwen-audio-3.1-realtime-flash", false},
	} {
		p := QwenProvider{WorkspaceID: "ws-123"}
		profile, err := p.profile(tc.model)
		if err != nil {
			t.Fatal(err)
		}
		endpoint, err := p.endpoint(profile)
		if err != nil || !strings.HasSuffix(endpoint, "/api-ws/v1/live?model="+tc.service) {
			t.Errorf("%q: endpoint = %q, %v", tc.model, endpoint, err)
		}
		cfg := SessionConfig{Model: tc.model}
		session := profile.sessionUpdate(cfg)["session"].(map[string]any)
		if session["model"] != tc.foreground || (session["turn_detection"] != nil) != tc.duplex || profile.duplex != tc.duplex {
			t.Errorf("%q: session = %v", tc.model, session)
		}
	}
}

func TestQwenLive4DelegationTargets(t *testing.T) {
	s := &qwenSession{profile: qwenLiveProfiles[qwenLive4Service], seenEvents: make(map[string]bool), seenOperations: make(map[string]bool)}
	update := s.translate([]byte(`{"type":"session.delegation.update","event_id":"e1","delegation_id":"call_2","target_delegation_id":"call_1","summary":"tomorrow instead"}`))
	if len(update) != 1 || update[0].Kind != EventDelegationCreated || update[0].Delegation.ID != "call_2" || update[0].Delegation.Supplement ||
		update[0].Delegation.Objective != "tomorrow instead" || update[0].Delegation.TargetID != "call_1" {
		t.Fatalf("update = %+v", update)
	}
	for _, tc := range []struct {
		frame       string
		kind        EventKind
		id, targets string
	}{
		{`{"type":"session.delegation.get","event_id":"e2","delegation_id":"g1","target_delegation_ids":[]}`, EventDelegationGet, "g1", ""},
		{`{"type":"session.delegation.get","event_id":"e3","delegation_id":"g2","target_delegation_ids":["call_2"]}`, EventDelegationGet, "g2", "call_2"},
		{`{"type":"session.delegation.cancel","event_id":"e4","delegation_id":"c1","target_delegation_id":"call_2"}`, EventDelegationCancel, "c1", "call_2"},
		{`{"type":"session.delegation.cancel","event_id":"e5","delegation_id":"c2","target_delegation_ids":["call_2","call_3"]}`, EventDelegationCancel, "c2", "call_2 call_3"},
	} {
		got := s.translate([]byte(tc.frame))
		if len(got) != 1 || got[0].Kind != tc.kind || got[0].Delegation.ID != tc.id || got[0].Delegation.TargetIDs == nil ||
			strings.Join(got[0].Delegation.TargetIDs, " ") != tc.targets {
			t.Errorf("%s: got %+v", tc.frame, got)
		}
	}
	for _, frame := range []string{
		`{"type":"session.delegation.created","event_id":"e1","delegation_id":"other"}`,
		`{"type":"session.delegation.cancel","event_id":"other","delegation_id":"c1","target_delegation_id":"call_3"}`,
		`{"type":"session.delegation.get","event_id":"new","delegation_id":"g"}`,
		`{"type":"session.delegation.get","event_id":"new","delegation_id":"g","target_delegation_ids":null}`,
		`{"type":"session.delegation.update","event_id":"new","delegation_id":"u","target_delegation_ids":["a"]}`,
		`{"type":"session.delegation.cancel","event_id":"new","delegation_id":"c","target_delegation_id":"a","target_delegation_ids":["b","c"]}`,
		`{"type":"session.delegation.cancel","event_id":"new","delegation_id":"c","target_delegation_ids":["a","a"]}`,
		`{"type":"session.delegation.cancel","event_id":"new","delegation_id":"c","target_delegation_ids":["a"]}`,
		`{"type":"session.delegation.cancel","event_id":"new","delegation_id":"c","target_delegation_id":" "}`,
	} {
		if got := s.translate([]byte(frame)); len(got) != 0 {
			t.Errorf("accepted duplicate or malformed operation: %s", frame)
		}
	}
	// Malformed frames must not claim IDs before a valid retry.
	if got := s.translate([]byte(`{"type":"session.delegation.cancel","event_id":"new","delegation_id":"c","target_delegation_id":"a"}`)); len(got) != 1 || got[0].Delegation.ID != "c" {
		t.Fatalf("lost cancel retry: %+v", got)
	}
}

func TestQwenLivePreviewClientSession(t *testing.T) {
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
			APIKey: "test", Model: qwenLivePreview, Instructions: "Use delegation.",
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
	send(`{"type":"session.delegation.cancel","event_id":"e3","delegation_id":"d1"}`)
	if d := next(EventDelegationCancel).Delegation; d.ID != "d1" || len(d.TargetIDs) != 0 {
		t.Fatalf("legacy cancellation lost its original binding: %+v", d)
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

func TestQwenTrafficWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := qwenDiagnostics{start: time.Now()}
		d.record(qwenTraffic{items: 1, textTokens: 400})
		time.Sleep(59 * time.Second)
		d.record(qwenTraffic{audioFrames: 2, inputBytes: 640, textTokens: 8})
		if got := d.recent(); got.items != 1 || got.textTokens != 408 {
			t.Fatalf("lost traffic inside the window: %+v", got)
		}
		time.Sleep(time.Second)
		d.record(qwenTraffic{commentary: 1, textTokens: 5})
		want := qwenTraffic{audioFrames: 2, inputBytes: 640, commentary: 1, textTokens: 13}
		if got := d.recent(); got != want {
			t.Fatalf("after reusing first bucket: got %+v, want %+v", got, want)
		}
		time.Sleep(time.Minute)
		if got := d.recent(); got != (qwenTraffic{}) {
			t.Fatalf("traffic after idle minute: %+v", got)
		}
	})
}

func TestQwenLiveDuplexTranscriptOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &qwenSession{
			seenEvents: make(map[string]bool),
			duplexSession: &duplexSession{
				jsonWebSocketTransport: &jsonWebSocketTransport{events: make(chan Event)},
				output:                 make(chan Event, 64),
				stop:                   make(chan struct{}),
			},
		}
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
		const launch = `{"type":"session.delegation.created","delegation_id":"launch","summary":"打开微信"}`
		send(`{"type":"session.input_transcript.delta","delta":"开"}`)
		next(EventTranscriptDelta)
		send(`{"type":"session.input_transcript.delta","delta":"微信"}`)
		next(EventTranscriptDelta)
		send(launch)
		early := next(EventDelegationCreated)
		if d := early.Delegation; d.CallerText != "开微信" || d.Objective != "打开微信" {
			t.Fatalf("delegation before caption completion: %+v", d)
		}
		send(`{"type":"session.input_transcript.delta","delta":"。"}`)
		next(EventTranscriptDelta)
		time.Sleep(time.Second)
		if final := next(EventTranscriptFinal); !final.HistoryOnly || !final.SyntheticFinal || final.AudioTurn == 0 || final.AudioTurn != early.AudioTurn {
			t.Fatalf("delegated speech could dispatch again: %+v", final)
		}
		send(launch)
		if d := next(EventDelegationCreated).Delegation; d.CallerText != "" {
			t.Fatalf("reused a consumed caption: %+v", d)
		}
		send(silence)
		send(`{"type":"session.input_transcript.delta","delta":"question","start_ms":1000,"end_ms":1400}`)
		next(EventTranscriptDelta)
		// Real audio can start before the first caption. The user's pending
		// transcript must appear before assistant text opens a draft.
		send(`{"type":"session.output_audio.delta","delta":"AQI="}`)
		first := next(EventResponseStarted).ResponseID
		next(EventAudio)
		send(`{"type":"session.output_transcript.delta","delta":"answer","start_ms":1500,"end_ms":1900}`)
		final := next(EventTranscriptFinal)
		if e := final; e.Role != "user" || e.Text != "question" || e.HistoryOnly || !e.SyntheticFinal || e.AudioTurn == early.AudioTurn {
			t.Fatalf("input = %+v", e)
		}
		next(EventTranscriptDelta)
		send(launch)
		late := next(EventDelegationCreated)
		if d := late.Delegation; d.CallerText != "question" || late.AudioTurn != final.AudioTurn {
			t.Fatalf("lost a recent caption after the reply started: %+v", d)
		}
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
		time.Sleep(3 * time.Second)
		next(EventTranscriptFinal)
		next(EventResponseDone)
		send(launch)
		if d := next(EventDelegationCreated).Delegation; d.CallerText != "" {
			t.Fatalf("reused a stale caption: %+v", d)
		}
		send(`{"type":"session.input_transcript.delta","delta":"打开微信"}`)
		next(EventTranscriptDelta)
		// Supplements and cancellations must not consume fresh speech.
		send(`{"type":"session.delegation.created","event_id":"sup","delegation_id":"launch","supplements":[{"summary":"extra"}]}`)
		if d := next(EventDelegationCreated).Delegation; !d.Supplement || d.CallerText != "" {
			t.Fatalf("supplement unexpectedly bound fresh speech: %+v", d)
		}
		s.events <- Event{Kind: EventDelegationCancel, Delegation: &Delegation{ID: "launch"}}
		synctest.Wait()
		next(EventDelegationCancel)
		send(`{"type":"session.delegation.created","event_id":"fresh","delegation_id":"fresh","summary":"打开微信"}`)
		if d := next(EventDelegationCreated).Delegation; d.CallerText != "打开微信" || !d.CallerPartial {
			t.Fatalf("supplement or cancel consumed fresh speech: %+v", d)
		}
		time.Sleep(time.Second)
		next(EventTranscriptFinal)
		// Oversized captions must retain CallerTooLong even when text is discarded.
		send(`{"type":"session.input_transcript.delta","delta":"` + strings.Repeat("a", 500) + `"}`)
		next(EventTranscriptDelta)
		send(`{"type":"session.delegation.created","event_id":"long","delegation_id":"long","summary":"打开微信"}`)
		if d := next(EventDelegationCreated).Delegation; !d.CallerTooLong || d.CallerText != "" {
			t.Fatalf("oversized caption lost CallerTooLong flag: %+v", d)
		}
		time.Sleep(time.Second)
		next(EventTranscriptFinal)
		// A 900 ms quiet timer flush without a delegation must still mark
		// SyntheticFinal so an unfinished prefix cannot start phone input.
		send(`{"type":"session.input_transcript.delta","delta":"打开短信"}`)
		next(EventTranscriptDelta)
		time.Sleep(time.Second)
		if e := next(EventTranscriptFinal); e.HistoryOnly || !e.SyntheticFinal || e.Text != "打开短信" {
			t.Fatalf("quiet timer flush must be SyntheticFinal and usable for history: %+v", e)
		}
		send(`{"type":"session.input_transcript.delta","delta":"打开微信"}`)
		next(EventTranscriptDelta)
		close(s.events)
		synctest.Wait()
		if e := next(EventTranscriptFinal); !e.HistoryOnly {
			t.Fatal("a disconnect made unfinished speech actionable")
		}
	})
}

func TestLiveTranscriptMetadataDelegationMarksUnfinishedCaptionPartial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event)
		output := make(chan Event, 32)
		stop := make(chan struct{})
		defer close(stop)
		tl := &liveTranscript{}
		go forwardDuplexTurns("test", tl, events, output, stop)
		events <- Event{Kind: EventTranscriptDelta, Role: "user", Text: "打开微信", TextSource: "audio", AudioStartMS: 100, AudioEndMS: 300}
		synctest.Wait()
		<-output // delta
		events <- Event{Kind: EventDelegationCreated, AudioStartMS: 350, Delegation: &Delegation{ID: "d1", FromTranscript: true}}
		synctest.Wait()
		time.Sleep(350 * time.Millisecond)
		synctest.Wait()
		ev := <-output
		if ev.Kind != EventDelegationCreated || ev.Delegation == nil || ev.Delegation.Objective != "打开微信" || !ev.Delegation.CallerPartial {
			t.Fatalf("unfinished metadata-only delegation must be marked CallerPartial: %+v", ev)
		}
	})
}

func TestDuplexFlushesPendingDelegationBeforeResponseDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event)
		output := make(chan Event, 32)
		stop := make(chan struct{})
		defer close(stop)
		tl := &liveTranscript{}
		go forwardDuplexTurns("test", tl, events, output, stop)
		events <- Event{Kind: EventTranscriptDelta, Role: "user", Text: "打开微信", TextSource: "audio", AudioStartMS: 100, AudioEndMS: 300}
		events <- Event{Kind: EventTranscriptDelta, Role: "assistant", Text: "好的", TextSource: "audio", AudioStartMS: 350, AudioEndMS: 450}
		synctest.Wait()
		// Delegation arrives right before the response finishes, while captionGrace (300ms) is active.
		events <- Event{Kind: EventDelegationCreated, AudioStartMS: 350, Delegation: &Delegation{ID: "d1", FromTranscript: true}}
		synctest.Wait()
		// Close stream or let outputTimer fire: EventDelegationCreated must precede EventResponseDone.
		events <- Event{Kind: EventClosed}
		synctest.Wait()
		delegationIdx, doneIdx := -1, -1
		var kinds []EventKind
		for len(output) > 0 {
			ev := <-output
			kinds = append(kinds, ev.Kind)
			if ev.Kind == EventDelegationCreated && delegationIdx < 0 {
				delegationIdx = len(kinds) - 1
			}
			if ev.Kind == EventResponseDone && doneIdx < 0 {
				doneIdx = len(kinds) - 1
			}
		}
		if delegationIdx < 0 || doneIdx < 0 || delegationIdx > doneIdx {
			t.Fatalf("delegation must be emitted before ResponseDone: delegationIdx=%d doneIdx=%d kinds=%v", delegationIdx, doneIdx, kinds)
		}
	})
}

func TestDuplexDisconnectDuringCaptionGraceKeepsUnfinishedDelegationPartial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan Event)
		output := make(chan Event, 32)
		stop := make(chan struct{})
		defer close(stop)
		tl := &liveTranscript{}
		go forwardDuplexTurns("test", tl, events, output, stop)
		// Assistant audio starts a response while the user caption is still unfinished.
		events <- Event{Kind: EventTranscriptDelta, Role: "user", Text: "打开微信", TextSource: "audio", AudioStartMS: 100, AudioEndMS: 300}
		events <- Event{Kind: EventAudio, PCM: []byte{0, 0x20, 0, 0x20}}
		events <- Event{Kind: EventDelegationCreated, AudioStartMS: 320, Delegation: &Delegation{ID: "d1", FromTranscript: true}}
		synctest.Wait()
		// Stream closes during caption grace before the user caption finishes.
		events <- Event{Kind: EventClosed}
		synctest.Wait()
		var gotDelegation *Event
		for len(output) > 0 {
			ev := <-output
			if ev.Kind == EventDelegationCreated {
				copyEv := ev
				gotDelegation = &copyEv
			}
		}
		if gotDelegation == nil || gotDelegation.Delegation == nil || !gotDelegation.Delegation.CallerPartial {
			t.Fatalf("disconnect during caption grace must keep unfinished delegation CallerPartial=true: %+v", gotDelegation)
		}
	})
}
