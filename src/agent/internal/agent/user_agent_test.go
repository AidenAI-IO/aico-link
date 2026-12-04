package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agenttask"
	"github.com/tmc/langchaingo/llms"
)

func TestUserAgentMigrationKeepsDisplayedHistoryArtifactsAndRollbackTurns(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir(), InputMode: "stt", Model: ModelConfig{Provider: "fake"}, UserAgentEnabled: true}
	backend := filepath.Join(cfg.ConfigDir, "sessions", "backend")
	if err := os.MkdirAll(backend, 0700); err != nil {
		t.Fatal(err)
	}
	m, err := contextmanager.NewContextManager(backend, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	attachment, err := m.StoreAttachment("image/png", []byte("image evidence"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "classic history", Attachments: []messages.Attachment{attachment}}); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(cfg.ConfigDir, "sessions", "user")
	if err := os.MkdirAll(user, 0700); err != nil {
		t.Fatal(err)
	}
	other, err := contextmanager.NewContextManager(user, "realtime")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "other history"}); err != nil {
		t.Fatal(err)
	}
	if err := migrateUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	adopted, err := contextmanager.LoadContextManagerFromCurrentSession(user)
	if err != nil {
		t.Fatal(err)
	}
	if adopted.GetSessionID() != m.GetSessionID() {
		t.Fatal("migration chose the target mode's old history")
	}
	assertTranscriptAttachment := func(manager *contextmanager.ContextManager, destination string) {
		t.Helper()
		rel, err := filepath.Rel(backend, attachment.FilePath)
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range manager.CloneMessageList() {
			if message.Content != "classic history" {
				continue
			}
			if len(message.Attachments) != 1 {
				t.Fatalf("history attachments: %#v", message.Attachments)
			}
			path := message.Attachments[0].FilePath
			if want := filepath.Join(destination, rel); path != want {
				t.Fatalf("transcript attachment path = %q, want %q", path, want)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "image evidence" {
				t.Fatalf("transcript attachment content = %q, error = %v", data, err)
			}
			return
		}
		t.Fatal("classic history missing from transcript")
	}
	assertTranscriptAttachment(adopted, user)
	if err := adopted.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "new unified turn"}); err != nil {
		t.Fatal(err)
	}
	if err := migrateUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.UserAgentEnabled = false
	if err := rollbackUserConversation(cfg); err != nil {
		t.Fatal(err)
	}
	restored, err := contextmanager.LoadContextManagerFromCurrentSession(backend)
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.CloneMessageList(); got[len(got)-1].Content != "new unified turn" {
		t.Fatal("rollback discarded new user turns")
	}
	assertTranscriptAttachment(restored, backend)
}

func TestUserAgentForegroundAndWorkerContextsAreIndependent(t *testing.T) {
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}, UserAgentEnabled: true})
	resolver := &testModelResolver{model: &scriptedModel{responses: []*llms.ContentResponse{contentResponse("user answer"), contentResponse("worker answer")}}}
	r := NewRuntimeWithDeps(cfg, resolver, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.EnableUserAgent(); err != nil {
		t.Fatal(err)
	}
	r.ConfigureUserAgent(nil, "Answer conversationally. Delegate device work.")
	if _, err := r.Run(context.Background(), RunRequest{Input: "user topic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RunWorker(context.Background(), "task-a", RunRequest{Input: "worker task", WaitForIdle: true}); err != nil {
		t.Fatal(err)
	}
	worker := r.workerSessions["task-a"]
	if worker == nil || worker.memories != r.memories || worker.phoneBridge != r.phoneBridge {
		t.Fatal("Worker duplicated shared services")
	}
	if worker.runGate == r.runGate || worker.executionSessionFolder() == r.executionSessionFolder() {
		t.Fatal("Worker shares foreground execution ownership")
	}
	for _, message := range r.UserContextDump().Messages {
		if strings.Contains(message.Content, "worker task") {
			t.Fatal("Worker input leaked into user history")
		}
	}
	for _, message := range worker.ContextDump().Messages {
		if strings.Contains(message.Content, "user topic") {
			t.Fatal("Worker inherited user conversation")
		}
	}
	previous, _ := r.UserAgentStreamIdentity()
	if err := r.ClearMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, _ := r.UserAgentStreamIdentity()
	if previous == next {
		t.Fatal("history clear reused old conversation identity")
	}
	for _, message := range r.UserContextDump().Messages {
		if message.Content == "user topic" {
			t.Fatal("cleared user turn survived")
		}
	}
	if r.contextManager.GetSessionID() != r.UserContextDump().SessionID {
		t.Fatal("history clear left a stale Classic writer")
	}
}

func TestUserAgentPortableContextKeepsToolsAndDropsProviderContinuation(t *testing.T) {
	folder := t.TempDir()
	m, err := contextmanager.NewContextManager(folder, "prompt")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AppendMessages([]messages.Message{{Role: messages.MessageRoleToolCall, ToolCalls: []messages.ToolCall{{ID: "call", Name: "create_agent_task", Arguments: `{"task":"look up"}`}}, ResponsesResponseID: "private", AnthropicThinkingBlocks: []json.RawMessage{json.RawMessage(`{"signature":"private"}`)}}, {Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{ToolCallID: "call", Name: "create_agent_task", Content: `{"id":"task-a"}`}}}}); err != nil {
		t.Fatal(err)
	}
	if err := portableUserContext(folder); err != nil {
		t.Fatal(err)
	}
	next, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil {
		t.Fatal(err)
	}
	list := next.CloneMessageList()
	if len(list[1].ToolCalls) != 1 || len(list[2].ToolResults) != 1 || list[1].ResponsesResponseID != "" || len(list[1].AnthropicThinkingBlocks) != 0 {
		t.Fatal("portable projection lost tool pairs or retained private continuation")
	}
}

func TestUserAgentPendingWorkerNoticeRecoveryNeverRestartsActions(t *testing.T) {
	cfg := Config{ConfigDir: t.TempDir()}
	r := &Runtime{config: cfg}
	m := agenttask.NewManager(nil)
	defer m.Close()
	if err := r.ConfigureWorkerDelivery(m); err != nil {
		t.Fatal(err)
	}
	task := agenttask.Task{ID: "task-a", Status: agenttask.StatusCompleted, Result: "completed evidence", UpdatedAt: time.Now().UTC()}
	store := workerDeliveryStore{inbox: r.userInbox}
	if err := store.Prepare(task); err != nil {
		t.Fatal(err)
	}
	recovered := agenttask.NewManager(nil)
	defer recovered.Close()
	if err := r.ConfigureWorkerDelivery(recovered); err != nil {
		t.Fatal(err)
	}
	pending := recovered.BeginTaskUpdateDelivery(recovered.DrainTerminalTasks())
	if len(pending) != 1 || pending[0].Result != task.Result {
		t.Fatal("pending report lost on restart")
	}
	recovered.CompleteTaskUpdateDelivery(pending)
	if len(r.userInbox.Pending()) != 0 {
		t.Fatal("delivered notice remained pending")
	}
}

type userAgentTaskRunner func(context.Context, string) (string, error)

func (f userAgentTaskRunner) Run(ctx context.Context, input string) (string, error) {
	return f(ctx, input)
}

func TestUserAgentGoalReplacementRejectsOldConfirmationToken(t *testing.T) {
	r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
	m := agenttask.NewManager(userAgentTaskRunner(func(ctx context.Context, _ string) (string, error) {
		agenttask.UserActionHandlerFromContext(ctx)(agenttask.UserAction{Reason: "Verify the device"})
		return "", nil
	}))
	defer m.Close()
	if err := r.ConfigureWorkerDelivery(m); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("original goal")
	if err != nil {
		t.Fatal(err)
	}
	waitAction := func(except string) agenttask.Task {
		t.Helper()
		deadline := time.After(time.Second)
		for {
			current, _ := m.Query(task.ID)
			if current.PendingUserAction != nil && current.PendingUserAction.ConfirmationToken != "" && current.PendingUserAction.ConfirmationToken != except {
				return current
			}
			select {
			case <-deadline:
				t.Fatal("missing fresh confirmation")
				return current
			case <-time.After(time.Millisecond):
			}
		}
	}
	first := waitAction("")
	oldToken := first.PendingUserAction.ConfirmationToken
	_ = m.BeginTaskUpdateDelivery(m.DrainUserActionTasks())
	if _, err := m.Update(task.ID, "replacement goal"); err != nil {
		t.Fatal(err)
	}
	second := waitAction(oldToken)
	if _, err := m.ContinueWithToken(task.ID, "done", oldToken); err == nil {
		t.Fatal("stale confirmation resumed changed work")
	}
	if _, err := m.ContinueWithToken(task.ID, "done", second.PendingUserAction.ConfirmationToken); err != nil {
		t.Fatal(err)
	}
}

func TestUserAgentLegacyRecallIsRemovedByHistoryClear(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "sessions", "user")
	archive := filepath.Join(dir, "sessions", "user-legacy-test")
	ctx := context.Background()
	for folder, topic := range map[string]string{user: "current discussion", archive: "archived discussion"} {
		if err := NewSessionChunkWriter(folder).WriteChunk(ctx, "test-session", []messages.Message{{Role: messages.MessageRoleUser, Content: topic}}, topic); err != nil {
			t.Fatal(err)
		}
	}
	store := NewMultiSessionChunkStore(user, archive, user)
	before, err := store.RecallChunks(ctx, ChunkRecallQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 {
		t.Fatalf("cross-store recall lost or duplicated history: %#v", before)
	}
	if err := clearUserConversationArchives(dir); err != nil {
		t.Fatal(err)
	}
	after, err := store.RecallChunks(ctx, ChunkRecallQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Summary != "current discussion" {
		t.Fatalf("cleared history remained recallable: %#v", after)
	}
}

func TestUserAgentHandoffKeepsDeviceExclusiveUntilTaskSettles(t *testing.T) {
	r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
	entered := make(chan string, 4)
	m := agenttask.NewManager(userAgentTaskRunner(func(ctx context.Context, input string) (string, error) {
		entered <- input
		if input == "first" {
			agenttask.UserActionHandlerFromContext(ctx)(agenttask.UserAction{Reason: "manual device action"})
		}
		return "done", nil
	}))
	defer m.Close()
	if err := r.ConfigureWorkerDelivery(m); err != nil {
		t.Fatal(err)
	}
	first, err := m.Create("first")
	if err != nil {
		t.Fatal(err)
	}
	if got := <-entered; got != "first" {
		t.Fatal(got)
	}
	second, err := m.Create("second")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	for {
		task, _ := m.Query(first.ID)
		if task.PendingUserAction != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("no handoff")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case got := <-entered:
		t.Fatalf("another GUI task ran during handoff: %s", got)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := m.Continue(first.ID, "resume first"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-entered:
		if got != "resume first" {
			t.Fatalf("device lease was stolen by %s", got)
		}
	case <-time.After(time.Second):
		t.Fatal("accepted handoff resume was not dispatched")
	}
	select {
	case got := <-entered:
		if got != "second" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatalf("queue did not resume after %s", second.ID)
	}
}

func TestUserAgentRollbackRestoresArchiveAfterInterruptedInstall(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	archive := filepath.Join(root, "user-legacy-test")
	if err := os.MkdirAll(archive, 0700); err != nil {
		t.Fatal(err)
	}
	m, err := contextmanager.NewContextManager(archive, "original realtime")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: "preserve this"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".user-agent-candidate-test"), 0700); err != nil {
		t.Fatal(err)
	}
	state := userConversationMigration{Version: 1, SourceMode: "stt", Candidate: ".user-agent-candidate-test", Archive: "user-legacy-test", Stage: "prepared"}
	if err := writeUserJSON(filepath.Join(root, ".user-agent-migration.json"), state); err != nil {
		t.Fatal(err)
	}
	if err := rollbackUserConversation(Config{ConfigDir: dir, InputMode: "realtime"}); err != nil {
		t.Fatal(err)
	}
	got, err := contextmanager.LoadContextManagerFromCurrentSession(filepath.Join(root, "user"))
	if err != nil {
		t.Fatal(err)
	}
	if list := got.CloneMessageList(); list[len(list)-1].Content != "preserve this" {
		t.Fatal("interrupted migration lost archived history")
	}
}

func TestUserAgentArchiveClearUsesLiteralDirectoryAndWorksAfterRollback(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, "profile[1]")
	sibling := filepath.Join(root, "profile1")
	for _, dir := range []string{cfgDir, sibling} {
		archive := filepath.Join(dir, "sessions", "backend-legacy-test")
		if err := NewSessionChunkWriter(archive).WriteChunk(context.Background(), "test", []messages.Message{{Role: messages.MessageRoleUser, Content: "private"}}, "private"); err != nil {
			t.Fatal(err)
		}
	}
	cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
	cfg.ConfigDir = cfgDir
	r := NewRuntimeWithDeps(cfg, nil, NewMemoryManager(""), NewBuiltinToolSet(HIDConfig{}, AudioConfig{}, SearchConfig{}, ProxyConfig{}), NewSkillIndex())
	defer r.Close()
	if err := r.ClearMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "sessions", "backend-legacy-test", "chunks")); !os.IsNotExist(err) {
		t.Fatal("rollback history was not cleared")
	}
	if _, err := os.Stat(filepath.Join(sibling, "sessions", "backend-legacy-test", "chunks")); err != nil {
		t.Fatal("history clear touched a sibling path")
	}
}

func TestUserAgentCancelDeliveringNoticeDoesNotRecoverIt(t *testing.T) {
	r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
	task := agenttask.Task{ID: "task", Status: agenttask.StatusCompleted, Result: "done", UpdatedAt: time.Now().UTC()}
	m := agenttask.NewManager(nil)
	defer m.Close()
	if err := r.ConfigureWorkerDelivery(m); err != nil {
		t.Fatal(err)
	}
	if err := (workerDeliveryStore{inbox: r.userInbox}).Prepare(task); err != nil {
		t.Fatal(err)
	}
	m.SetDeliveryStore(workerDeliveryStore{inbox: r.userInbox}, []agenttask.Task{task})
	claimed := m.BeginTaskUpdateDelivery(m.DrainTerminalTasks())
	if _, _, err := m.Cancel(task.ID); err != nil {
		t.Fatal(err)
	}
	m.CompleteTaskUpdateDelivery(claimed)
	recovered := agenttask.NewManager(nil)
	defer recovered.Close()
	if err := r.ConfigureWorkerDelivery(recovered); err != nil {
		t.Fatal(err)
	}
	if pending := recovered.DrainTerminalTasks(); len(pending) != 0 {
		t.Fatal("cancelled announcement recovered after delivery")
	}
}

func TestUserAgentWorkerResultIsDurableBeforeForegroundClaimsIt(t *testing.T) {
	r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
	m := agenttask.NewManager(userAgentTaskRunner(func(context.Context, string) (string, error) { return "verified result", nil }))
	defer m.Close()
	if err := r.ConfigureWorkerDelivery(m); err != nil {
		t.Fatal(err)
	}
	task, err := m.Create("work")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	for {
		current, _ := m.Query(task.ID)
		if current.Status == agenttask.StatusCompleted {
			break
		}
		select {
		case <-deadline:
			t.Fatal("task did not finish")
		case <-time.After(time.Millisecond):
		}
	}
	recovered := agenttask.NewManager(nil)
	defer recovered.Close()
	if err := r.ConfigureWorkerDelivery(recovered); err != nil {
		t.Fatal(err)
	}
	if pending := recovered.DrainTerminalTasks(); len(pending) != 1 || pending[0].Result != "verified result" {
		t.Fatal("unclaimed Worker result was not recovered")
	}
}

func TestUserAgentWorkerNoticeSurvivesPublicProjection(t *testing.T) {
	input := Message{Type: "notice", Content: "task completed", Notices: []messages.NoticeEvent{{EventID: "worker-result", DeliveryClass: "USER_NOTICE", TaskID: "task-a"}}}
	got, ok := normalizePublicMessage(input)
	if !ok || got.Type != "notice" || got.Role != "notice" || len(got.Notices) != 1 || got.Notices[0].EventID != "worker-result" {
		t.Fatalf("Worker notice dropped by public event normalization: %#v %v", got, ok)
	}
}

func TestUserAgentMemoryConsolidationReadsCanonicalHistoryInBothModes(t *testing.T) {
	t.Setenv(memoryDocsEnvVar, "1")
	for _, mode := range []string{"stt", "realtime"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{ConfigDir: t.TempDir(), InputMode: mode, UserAgentEnabled: true}
			for folder, text := range map[string]string{"user": "I prefer coffee without sugar.", "backend": "legacy delegated device task"} {
				manager, err := contextmanager.NewContextManager(filepath.Join(cfg.ConfigDir, "sessions", folder), "system")
				if err != nil {
					t.Fatal(err)
				}
				if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: text, Timestamp: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			memoryDir := t.TempDir()
			scripted := &memoryDocsScriptedModel{responses: []string{`{"actions": [], "done": true}`}}
			r := &Runtime{config: cfg, userAgent: true, memoryPlane: &FilesystemMemoryPlane{longTerm: NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"))}}
			consolidator := r.memoryDocsConsolidator(cfg, scripted)
			if consolidator == nil {
				t.Fatal("memory consolidation unavailable")
			}
			if err := consolidator.ConsolidateIfStale(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(scripted.inputs) != 1 || !strings.Contains(scripted.inputs[0], "coffee without sugar") || strings.Contains(scripted.inputs[0], "legacy delegated device task") {
				t.Fatalf("consolidation read the wrong conversation: %v", scripted.inputs)
			}
		})
	}
}

func TestUserAgentReservedHandoffCanResumeWithFullPeerQueue(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			r := &Runtime{config: Config{ConfigDir: t.TempDir()}}
			m := agenttask.NewManager(userAgentTaskRunner(func(ctx context.Context, input string) (string, error) {
				if input == "first" {
					agenttask.UserActionHandlerFromContext(ctx)(agenttask.UserAction{Reason: "manual action"})
					return "", nil
				}
				if input == "peer" {
					<-ctx.Done()
					return "", ctx.Err()
				}
				return "resumed", nil
			}))
			defer m.Close()
			if err := r.ConfigureWorkerDelivery(m); err != nil {
				t.Fatal(err)
			}
			first, err := m.Create("first")
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.After(3 * time.Second)
			for {
				task, _ := m.Query(first.ID)
				if task.PendingUserAction != nil {
					break
				}
				select {
				case <-deadline:
					t.Fatal("no handoff")
				case <-time.After(time.Millisecond):
				}
			}
			full := false
			for range 1000 {
				if _, err := m.Create("peer"); err != nil {
					full = true
					break
				}
			}
			if !full {
				t.Fatal("peer queue did not enforce its bound")
			}
			if replace {
				_, err = m.Update(first.ID, "replacement goal")
			} else {
				_, err = m.Continue(first.ID, "resume")
			}
			if err != nil {
				t.Fatalf("device owner could not resume with full peer queue: %v", err)
			}
			for {
				task, _ := m.Query(first.ID)
				if task.Status == agenttask.StatusCompleted {
					break
				}
				select {
				case <-deadline:
					t.Fatalf("reserved task did not settle: %#v", task)
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
}

func TestUserAgentMigrationRejectsSymlinkedSourceAndRollbackNeedsNoArchive(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	manager, err := contextmanager.NewContextManager(target, "source history")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "backend")); err != nil {
		t.Fatal(err)
	}
	if err := migrateUserConversation(Config{ConfigDir: dir, InputMode: "stt"}); err == nil {
		t.Fatal("symlinked source silently installed an empty conversation")
	}
	if contextmanager.CurrentSessionID(target) != manager.GetSessionID() {
		t.Fatal("migration touched original history")
	}
	if err := os.MkdirAll(filepath.Join(root, ".user-agent-candidate-empty"), 0700); err != nil {
		t.Fatal(err)
	}
	state := userConversationMigration{Version: 1, SourceMode: "stt", Stage: "prepared", Candidate: ".user-agent-candidate-empty", Archive: "user-legacy-absent"}
	if err := writeUserJSON(filepath.Join(root, ".user-agent-migration.json"), state); err != nil {
		t.Fatal(err)
	}
	if err := rollbackUserConversation(Config{ConfigDir: dir, InputMode: "stt"}); err != nil {
		t.Fatalf("rollback required an archive that never existed: %v", err)
	}
}
