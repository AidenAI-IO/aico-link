package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/realtimevoice"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	streamcontract "aico-agent/internal/stream"

	"github.com/gorilla/websocket"
)

// Neither kind of commentary requires a user message, a tool call, or
// an explicit response.create.
func TestMossVoiceNotificationsAndTaskDelivery(t *testing.T) {
	previous := decideRealtimeInterruptedResult
	decideRealtimeInterruptedResult = func(context.Context, *agent.Runtime, string, string) agent.InterruptedReportVerdict {
		return agent.InterruptedReportWanted
	}
	defer func() { decideRealtimeInterruptedResult = previous }()
	connected := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			connected <- conn
		}
	}))
	defer server.Close()
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Locale = "zh-CN"
	cfg.InputMode = "realtime"
	cfg.VoiceModel = agent.VoiceModelConfig{Provider: "moss", Endpoint: "ws" + strings.TrimPrefix(server.URL, "http"), APIKey: "test"}
	cfg.Audio = agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}
	runtime := agent.NewRuntimeWithDeps(cfg, nil, nil, nil, agent.NewSkillIndex())
	defer runtime.Close()
	if err := runtime.VoiceNotificationSink().Publish(context.Background(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatal(err)
	}
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report ready"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	sink := &lockedSemanticSink{}
	go func() {
		done <- runRealtimeSessionWithSink(cfg, signals, runtime, tasks, sink, nil)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	var conn *websocket.Conn
	select {
	case conn = <-connected:
		defer conn.Close()
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("Moss did not connect")
	}
	send := func(action string, data map[string]any) {
		t.Helper()
		if err := conn.WriteJSON(map[string]any{"action": action, "data": data}); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want string) map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		for {
			kind, body, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("waiting for %s: %v", want, err)
			}
			if kind == websocket.BinaryMessage {
				continue
			}
			var frame map[string]any
			if err := json.Unmarshal(body, &frame); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(frame["action"].(string), "playback.") {
				continue
			}
			if frame["action"] != want {
				t.Fatalf("expected %s, got %s", want, body)
			}
			return frame
		}
	}
	next("attach_session")
	send("session_attached", map[string]any{"session_id": "test"})
	next("session.update")
	send("session.updated", nil)
	next("mic_state")
	accept := func(want string) {
		t.Helper()
		frame := next("session.commentary.append")
		eventID, _ := frame["event_id"].(string)
		if eventID == "" || len(eventID) > 256 || frame["content"] != want || frame["status"] != "completed" || frame["delegation_id"] != nil {
			t.Fatalf("unexpected commentary: %v", frame)
		}
		send("session.commentary.appended", map[string]any{"client_event_id": eventID})
	}
	announce := func(id, want string) {
		t.Helper()
		accept(want)
		send("response.created", map[string]any{"run_id": id})
		send("response.audio.context", map[string]any{"run_id": id, "chunk_id": "chunk-" + id})
		if err := conn.WriteMessage(websocket.BinaryMessage, make([]byte, 6400)); err != nil {
			t.Fatal(err)
		}
	}
	announce("storage", "另外提醒一下，设备存储空间不足。")
	send("output.transcript.updated", map[string]any{"run_id": "storage", "text": "设备存储空间不足"})
	send("output.transcript.done", map[string]any{"run_id": "storage", "text": "设备存储空间不足"})
	send("response.ended", map[string]any{"run_id": "storage", "status": "completed"})
	if _, err := tasks.Create("prepare report"); err != nil {
		t.Fatal(err)
	}
	// An append acknowledgement alone does not mean the report was heard.
	// If the user speaks first, the reply to them must not consume it.
	accept("report ready")
	send("input.speech.started", nil)
	send("input.speech.stopped", nil)
	send("input.transcript.done", map[string]any{"text": "现在几点了？"})
	send("response.created", map[string]any{"run_id": "time"})
	send("response.ended", map[string]any{"run_id": "time", "status": "completed"})
	announce("report", "report ready")
	for _, event := range sink.snapshot() {
		if event.ResponseID == "storage" && (event.Kind == streamcontract.EventTextDelta || event.Kind == streamcontract.EventTextFinal) {
			t.Fatal("private reminder appeared in chat")
		}
	}
	// Moss can interrupt without sending response.ended. An interrupted
	// report must not require SendText for the silent note or count as heard.
	send("input.speech.started", nil)
	send("response.interrupted", map[string]any{"run_id": "report"})
	send("input.speech.stopped", nil)
	send("input.transcript.done", map[string]any{"text": "请再说一次"})
	send("response.created", map[string]any{"run_id": "reply"})
	send("response.ended", map[string]any{"run_id": "reply", "status": "completed"})
	announce("retry", "report ready")
	if len(q.ListPending()) != 1 {
		t.Fatal("task acknowledged before playback finished")
	}
	changed := q.Subscribe()
	send("response.ended", map[string]any{"run_id": "retry", "status": "completed"})
	select {
	case <-changed:
		if len(q.ListPending()) != 0 {
			t.Fatal("completed notification did not acknowledge the task")
		}
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no task acknowledgement after playback")
	}
}

func TestRealtimeCommentaryBatchSeparatesStatusAndBoundsContent(t *testing.T) {
	tasks := []agenttask.Task{
		{ID: "first", Status: agenttask.StatusCompleted, Result: strings.Repeat("甲", 48)},
		{ID: "second", Status: agenttask.StatusCompleted, Result: "ready"},
		{ID: "third", Status: agenttask.StatusFailed, Error: "private error"},
		{ID: "fourth", Status: agenttask.StatusRunning, PendingUserAction: &agenttask.UserAction{Reason: "Please sign in"}},
	}
	for i, want := range []string{"completed", "completed", "failed", "in_progress"} {
		message, status, sent := realtimeCommentaryBatch(tasks[i:], nil, "en-US", 50)
		if sent != 1 || status != want || message == "" || strings.Contains(message, "private error") || strings.Contains(message, "task_id=") {
			t.Fatalf("batch %d: got %d tasks, status=%s, content=%q", i, sent, status, message)
		}
	}
	if message, _, count := realtimeCommentaryBatch(tasks, nil, "en-US", 2000); count != 2 || message != tasks[0].Result+" ready" {
		t.Fatalf("unexpected combined result: %q (%d tasks)", message, count)
	}
}

func TestRealtimeTaskEventAckFollowsTextHistory(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.VoiceModel.Provider = "gemini"
	q, err := eventqueue.Open(filepath.Join(cfg.ConfigDir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "report ready"})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create("prepare report"); err != nil {
		t.Fatal(err)
	}
	var server agent.Server
	voice := server.ClaimRealtimeVoiceSession(cfg, agent.RealtimeAudioRouteText)
	s := &busyTestSession{events: make(chan realtimevoice.Event, 4), created: make(chan struct{}, 1), closed: make(chan struct{})}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("gemini", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, nil, tasks, registry, nil, 5*time.Second, voice)
		close(done)
	}()
	defer func() {
		signals <- os.Interrupt
		<-done
	}()
	select {
	case <-s.created:
	case err := <-done:
		t.Fatalf("session ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("task update did not request a response")
	}
	if pending := q.ListPending(); len(pending) != 1 {
		t.Fatalf("before reply, pending = %+v", pending)
	}
	changed := q.Subscribe()
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted, ResponseID: "reply"}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventTranscriptDelta, ResponseID: "reply", Role: "assistant", TextSource: "text", Text: "Your report is ready."}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone, ResponseID: "reply", Status: "completed"}
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("text reply did not acknowledge the event")
	}
	if pending := q.ListPending(); len(pending) != 0 {
		t.Fatalf("after reply, pending = %+v", pending)
	}
	history, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history.MessageListDump().Messages {
		if message.Role == messages.MessageRoleAssistant && message.Content == "Your report is ready." {
			return
		}
	}
	t.Fatal("text reply was missing from history after acknowledgement")
}

// Like Seed, this provider can speak a notification but cannot send a prompt
// or issue response.create. Its speech comes back without a text transcript.
type directSpeechSession struct {
	*fakeRealtimeSession
	spoken chan string
}

func (s *directSpeechSession) SendNotification(ctx context.Context, text string) error {
	select {
	case s.spoken <- text:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRealtimeDirectSpeechUsesNotificationAndTaskQueues(t *testing.T) {
	cfg := agent.DefaultConfig()
	cfg.ConfigDir = t.TempDir()
	cfg.Locale = "en-US"
	cfg.VoiceModel.Provider = "volcengine"
	cfg.Audio = agent.AudioConfig{Backend: "audio_service", Socket: busyTestAudio(t), SampleRate: 16000, Channels: 1, BitWidth: 16}
	runtime := agent.NewRuntimeWithDeps(cfg, nil, nil, nil, agent.NewSkillIndex())
	defer runtime.Close()
	if err := runtime.VoiceNotifications().RegisterPersistentText("storage", agent.SeverityWarning, cfg.Locale, "Storage is low."); err != nil {
		t.Fatal(err)
	}
	if err := runtime.VoiceNotificationSink().Publish(t.Context(), agent.VoiceNotificationEvent{
		Code: "storage", Severity: agent.SeverityWarning, State: agent.VoiceNotificationActive, DedupeKey: "storage:device",
	}); err != nil {
		t.Fatal(err)
	}
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(staticTaskRunner{result: "<tts>Your report is ready.</tts> Unspoken details."})
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	s := &directSpeechSession{
		fakeRealtimeSession: &fakeRealtimeSession{
			info: realtimevoice.SessionInfo{
				InputSampleRate: 16000, OutputSampleRate: 24000,
				Capabilities: realtimevoice.Capabilities{
					ServerAuthoritativeInterruption:  true,
					ServerAuthoritativeTurnDetection: true,
					InputTranscriptDisplayOnly:       true,
				},
			},
			events: make(chan realtimevoice.Event, 16),
		},
		spoken: make(chan string, 4),
	}
	registry := realtimevoice.NewProviderRegistry()
	registry.Register("volcengine", func(realtimevoice.ProviderConfig) realtimevoice.Provider { return busyTestProvider{s} })
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runRealtimeSessionWithRegistryAndSink(cfg, signals, runtime, tasks, registry, nil, 5*time.Second, nil)
		close(done)
	}()
	defer func() {
		busyTestStillPlaying.Store(false)
		signals <- os.Interrupt
		<-done
		close(s.events)
	}()
	expect := func(want string) {
		t.Helper()
		select {
		case text := <-s.spoken:
			if text != want {
				t.Fatalf("direct speech = %q, want %q", text, want)
			}
		case err := <-done:
			t.Fatalf("session ended: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("no direct speech for %q", want)
		}
	}
	play := func() {
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventAudio, PCM: make([]byte, 640)}
		s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone}
	}
	expect("Storage is low.")
	busyTestStillPlaying.Store(true)
	play()
	if _, err := tasks.Create("private task prompt"); err != nil {
		t.Fatal(err)
	}
	select {
	case text := <-s.spoken:
		t.Fatalf("overlapped pending playback with %q", text)
	case <-time.After(800 * time.Millisecond):
	}
	busyTestStillPlaying.Store(false)
	expect("Your report is ready.")
	// A cancellation before the first audio must release the attempt for retry.
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventInterruption}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseCancelled}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseStarted}
	select {
	case text := <-s.spoken:
		t.Fatalf("report retried during the user's turn: %q", text)
	case <-time.After(600 * time.Millisecond):
	}
	s.events <- realtimevoice.Event{Kind: realtimevoice.EventResponseDone}
	expect("Your report is ready.")
	busyTestStillPlaying.Store(true)
	changed := q.Subscribe()
	play()
	select {
	case <-changed:
		t.Fatal("task acknowledged before playback drained")
	case <-time.After(150 * time.Millisecond):
	}
	busyTestStillPlaying.Store(false)
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("task was not acknowledged after playback")
	}
	if len(q.ListPending()) != 0 || runtime.PrepareVoiceNotification(t.Context()).DeliveryToken != "" {
		t.Fatal("notification or task still pending")
	}
	history, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(cfg.ConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	var replies []string
	for _, m := range history.MessageListDump().Messages {
		if m.Role == messages.MessageRoleAssistant {
			replies = append(replies, m.Content)
		}
	}
	if len(replies) != 1 || replies[0] != "Your report is ready." {
		t.Fatalf("expected the task speech but not the private notification in history: %q", replies)
	}
}

func TestRealtimeTaskQueryIncludesActionConfirmationFields(t *testing.T) {
	task := agenttask.Task{ID: "task", GoalRevision: 4, PendingUserAction: &agenttask.UserAction{ID: "action"}}
	var reply struct {
		Tasks []struct {
			PendingUserAction *agenttask.UserAction `json:"pending_user_action"`
			Revision          uint64                `json:"goal_revision"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(realtimeToolJSON(newRealtimeTaskQuery([]agenttask.Task{task}))), &reply); err != nil {
		t.Fatal(err)
	}
	if len(reply.Tasks) != 1 || reply.Tasks[0].Revision != task.GoalRevision || reply.Tasks[0].PendingUserAction == nil || reply.Tasks[0].PendingUserAction.ID != task.PendingUserAction.ID {
		t.Fatalf("query omitted action confirmation fields: %+v", reply)
	}
}

func TestUserAgentStandbyActionWaitsForConfirmation(t *testing.T) {
	q, err := eventqueue.Open("")
	if err != nil {
		t.Fatal(err)
	}
	tasks := agenttask.NewManager(userAgentRunnerFunc(func(ctx context.Context, _ string) (string, error) {
		return "", agenttask.UserActionPublisherFromContext(ctx)(agenttask.UserAction{Reason: "Please sign in", SuggestedAction: "Open Settings"})
	}))
	defer tasks.Close()
	if err := tasks.SetDeliveryQueue(q); err != nil {
		t.Fatal(err)
	}
	changed := q.Subscribe()
	task, err := tasks.Create("check settings")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(time.Second):
		t.Fatal("action not published")
	}
	events := newRealtimeTaskEvents(tasks)
	var standby standbyDelivery
	standby.poll(events, func(_ context.Context, body string) (bool, error) {
		if !strings.Contains(body, "Please sign in") || !strings.Contains(body, "Open Settings") {
			t.Errorf("missing action details: %q", body)
		}
		return true, nil
	})
	// Activation must collect a successful in-flight reply before reading.
	standby.finish(events)
	pending := q.ListPending()
	if len(pending) != 1 || tasks.ActionDelivery(task.ID, pending[0].ID) != agenttask.ActionAwaitingUser || len(events.pending()) != 0 {
		t.Fatalf("notified action was repeated or treated as confirmed: %+v", pending)
	}
}
