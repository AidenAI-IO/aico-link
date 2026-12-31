package agent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type TaskEpisodeStore struct {
	rootDir    string
	cacheMu    sync.Mutex
	indexCache taskEpisodeIndexCache
}

type taskEpisodeIndexCache struct {
	signature    memoryFileSignature
	logSignature memoryFileSignature
	index        episodeIndex
	valid        bool
}

type TaskEpisode struct {
	ID            string `yaml:"id" json:"id"`
	TaskID        string `yaml:"task_id,omitempty" json:"task_id,omitempty"`
	TaskCreatedAt string `yaml:"task_created_at,omitempty" json:"task_created_at,omitempty"`
	// HistoryHidden excludes a deleted task from history until retention removes the episode.
	HistoryHidden bool `yaml:"history_hidden,omitempty" json:"history_hidden,omitempty"`
	// HistoryCursor marks the execution that positioned the task just before deletion.
	HistoryCursor       bool                   `yaml:"history_cursor,omitempty" json:"history_cursor,omitempty"`
	Status              string                 `yaml:"status" json:"status"`
	StartedAt           string                 `yaml:"started_at" json:"started_at"`
	EndedAt             string                 `yaml:"ended_at" json:"ended_at"`
	UserGoal            string                 `yaml:"user_goal" json:"user_goal"`
	NormalizedGoal      map[string]string      `yaml:"normalized_goal,omitempty" json:"normalized_goal,omitempty"`
	DeviceScope         map[string]string      `yaml:"device_scope,omitempty" json:"device_scope,omitempty"`
	InitialState        TaskEpisodeState       `yaml:"initial_state,omitempty" json:"initial_state,omitempty"`
	Outcome             TaskEpisodeOutcome     `yaml:"outcome" json:"outcome"`
	RetrievedMemoryRefs []string               `yaml:"retrieved_memory_refs,omitempty" json:"retrieved_memory_refs,omitempty"`
	ReusableLessons     []string               `yaml:"reusable_lessons,omitempty" json:"reusable_lessons,omitempty"`
	FailureCauses       []string               `yaml:"failure_causes,omitempty" json:"failure_causes,omitempty"`
	Conflicts           []string               `yaml:"conflicts,omitempty" json:"conflicts,omitempty"`
	Tags                []string               `yaml:"tags,omitempty" json:"tags,omitempty"`
	Entities            []string               `yaml:"entities,omitempty" json:"entities,omitempty"`
	Events              []TaskEpisodeEvent     `yaml:"-" json:"events,omitempty"`
	Extra               map[string]interface{} `yaml:"extra,omitempty" json:"extra,omitempty"`
}

type TaskEpisodeState struct {
	Summary       string `yaml:"summary,omitempty" json:"summary,omitempty"`
	ScreenshotRef string `yaml:"screenshot_ref,omitempty" json:"screenshot_ref,omitempty"`
}

type TaskEpisodeOutcome struct {
	Success        bool   `yaml:"success" json:"success"`
	FinalState     string `yaml:"final_state,omitempty" json:"final_state,omitempty"`
	FinalAnswer    string `yaml:"final_answer,omitempty" json:"final_answer,omitempty"`
	VerifierReason string `yaml:"verifier_reason,omitempty" json:"verifier_reason,omitempty"`
	FailureReason  string `yaml:"failure_reason,omitempty" json:"failure_reason,omitempty"`
}

type TaskEpisodeEvent struct {
	EventID            string                 `json:"event_id" yaml:"event_id"`
	Ts                 string                 `json:"ts" yaml:"ts"`
	Type               string                 `json:"type" yaml:"type"`
	Role               string                 `json:"role,omitempty" yaml:"role,omitempty"`
	Objective          string                 `json:"objective,omitempty" yaml:"objective,omitempty"`
	CompletionCriteria []string               `json:"completion_criteria,omitempty" yaml:"completion_criteria,omitempty"`
	Plan               []string               `json:"plan,omitempty" yaml:"plan,omitempty"`
	NextStep           string                 `json:"next_step,omitempty" yaml:"next_step,omitempty"`
	ToolName           string                 `json:"tool_name,omitempty" yaml:"tool_name,omitempty"`
	ToolInput          string                 `json:"tool_input,omitempty" yaml:"tool_input,omitempty"`
	ToolError          *ToolError             `json:"tool_error,omitempty" yaml:"tool_error,omitempty"`
	Content            string                 `json:"content,omitempty" yaml:"content,omitempty"`
	SpeechEligible     bool                   `json:"speech_eligible,omitempty" yaml:"speech_eligible,omitempty"`
	Observation        string                 `json:"observation,omitempty" yaml:"observation,omitempty"`
	ScreenshotRef      string                 `json:"screenshot_ref,omitempty" yaml:"screenshot_ref,omitempty"`
	CanFinish          *bool                  `json:"can_finish,omitempty" yaml:"can_finish,omitempty"`
	NeedsReplan        bool                   `json:"needs_replan,omitempty" yaml:"needs_replan,omitempty"`
	Reason             string                 `json:"reason,omitempty" yaml:"reason,omitempty"`
	IsError            bool                   `json:"is_error,omitempty" yaml:"is_error,omitempty"`
	ObservedState      *observedWorldState    `json:"observed_state,omitempty" yaml:"observed_state,omitempty"`
	RawObservation     string                 `json:"-" yaml:"-"`
	DurationMs         *int64                 `json:"duration_ms,omitempty" yaml:"duration_ms,omitempty"`
	Metadata           map[string]interface{} `json:"metadata,omitempty" yaml:"metadata,omitempty"`
}

const sensitiveToolResultRedaction = "[sensitive tool result omitted]"

type episodeIndex struct {
	Version   int    `yaml:"version"`
	UpdatedAt string `yaml:"updated_at"`
	// AbsorbedLog is the id of the update log this snapshot already contains.
	// A log with this id left behind by an interrupted compaction is skipped.
	AbsorbedLog string              `yaml:"absorbed_log,omitempty"`
	Episodes    []episodeIndexEntry `yaml:"episodes"`
}

type episodeIndexEntry struct {
	ID             string   `yaml:"id" json:"id"`
	TaskID         string   `yaml:"task_id,omitempty" json:"task_id,omitempty"`
	HistoryHidden  bool     `yaml:"history_hidden,omitempty" json:"history_hidden,omitempty"`
	HistoryCursor  bool     `yaml:"history_cursor,omitempty" json:"history_cursor,omitempty"`
	File           string   `yaml:"file" json:"file"`
	EventsFile     string   `yaml:"events_file" json:"events_file"`
	Status         string   `yaml:"status" json:"status"`
	UserGoal       string   `yaml:"user_goal" json:"user_goal"`
	Summary        string   `yaml:"summary" json:"summary"`
	Success        bool     `yaml:"success" json:"success"`
	StartedAt      string   `yaml:"started_at" json:"started_at"`
	EndedAt        string   `yaml:"ended_at" json:"ended_at"`
	Tags           []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	Entities       []string `yaml:"entities,omitempty" json:"entities,omitempty"`
	FailureReason  string   `yaml:"failure_reason,omitempty" json:"failure_reason,omitempty"`
	VerifierReason string   `yaml:"verifier_reason,omitempty" json:"verifier_reason,omitempty"`
}

type EpisodeRecorder struct {
	mu           sync.Mutex
	id           string
	startedAt    time.Time
	request      MemoryRetrieveRequest
	retrieved    MemoryContext
	recalledRefs []string
	// priorUserTexts are the user's messages from the turns just before this
	// run; see UserTexts.
	priorUserTexts        []string
	events                []TaskEpisodeEvent
	counter               int
	store                 *TaskEpisodeStore
	started               bool
	startErr              error
	benchmarkToolEvidence bool
}

type episodeRecorderCtxKey struct{}

// WithEpisodeRecorder attaches the active EpisodeRecorder to ctx so tools (e.g.
// recall_memory) can record which memories they surfaced during a run.
func WithEpisodeRecorder(ctx context.Context, recorder *EpisodeRecorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, episodeRecorderCtxKey{}, recorder)
}

// EpisodeRecorderFromContext returns the EpisodeRecorder attached to ctx, or nil
// when none was installed.
func EpisodeRecorderFromContext(ctx context.Context) *EpisodeRecorder {
	if recorder, ok := ctx.Value(episodeRecorderCtxKey{}).(*EpisodeRecorder); ok {
		return recorder
	}
	return nil
}

// taskEpisodeStoreLocks serializes writers per episodes directory. Several
// stores open the same directory (the runtime's, lifecycle verification, the
// storage cleaner), so a per-instance mutex would not protect the index.
var taskEpisodeStoreLocks sync.Map

// lock takes the directory's write lock and returns the unlock function.
func (s *TaskEpisodeStore) lock() func() {
	value, _ := taskEpisodeStoreLocks.LoadOrStore(filepath.Clean(s.rootDir), &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func NewTaskEpisodeStore(rootDir string) *TaskEpisodeStore {
	return &TaskEpisodeStore{rootDir: rootDir}
}

func NewEpisodeRecorder(req MemoryRetrieveRequest, retrieved MemoryContext) *EpisodeRecorder {
	return newEpisodeRecorder(req, retrieved, nil)
}

func NewPersistentEpisodeRecorder(req MemoryRetrieveRequest, retrieved MemoryContext, store *TaskEpisodeStore) *EpisodeRecorder {
	return newEpisodeRecorder(req, retrieved, store)
}

func newEpisodeRecorder(req MemoryRetrieveRequest, retrieved MemoryContext, store *TaskEpisodeStore) *EpisodeRecorder {
	startedAt := time.Now().UTC()
	id := strings.TrimSpace(req.EpisodeID)
	if id == "" {
		id = newTaskEpisodeID(startedAt)
	}
	return &EpisodeRecorder{
		id:        id,
		startedAt: startedAt,
		request:   req,
		retrieved: retrieved,
		store:     store,
	}
}

func newTaskEpisodeID(ts time.Time) string {
	return "ep_" + strconvTimeID(ts)
}

func (r *EpisodeRecorder) ID() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

func (r *EpisodeRecorder) setStartedAtIfEarlier(startedAt time.Time) {
	if r == nil || startedAt.IsZero() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	startedAt = startedAt.UTC()
	if r.startedAt.IsZero() || startedAt.Before(r.startedAt) {
		r.startedAt = startedAt
	}
}

func (r *EpisodeRecorder) Start(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.started {
		err := r.startErr
		r.mu.Unlock()
		return err
	}
	r.started = true
	if r.store == nil {
		r.mu.Unlock()
		return nil
	}
	episode := r.baseEpisodeLocked("running", time.Time{})
	r.mu.Unlock()

	if _, err := r.store.StartEpisode(ctx, episode); err != nil {
		r.mu.Lock()
		r.startErr = err
		r.mu.Unlock()
		return err
	}
	return nil
}

func (r *EpisodeRecorder) RecordDefaultFinish(answer string) {
	if r == nil {
		return
	}
	r.append(TaskEpisodeEvent{
		Type:    "default_finish",
		Role:    "agent",
		Content: strings.TrimSpace(answer),
	})
}

func (r *EpisodeRecorder) RecordEvent(event TaskEpisodeEvent) {
	if r == nil {
		return
	}
	r.append(event)
}

func (r *EpisodeRecorder) RecordExecution(result ToolCallExecutionResult) {
	if r == nil {
		return
	}

	toolName := toolCallName(result.Call)
	input := normalizeToolInput(result.Call.Action.ToolInput)
	content := toolContentFromAction(result.Call.Action)
	redact := toolResultIsSensitive(toolName) || result.Result.containsPrivateDeviceData()
	redactInput := redact && !r.benchmarkToolEvidence
	if redactInput {
		var fields map[string]any
		_ = json.Unmarshal([]byte(input), &fields)
		input = jsonString(deviceCLIOperationInput(toolName, fields))
		content = ""
	}
	callEvent := TaskEpisodeEvent{
		Type:      runEventToolCall,
		Role:      "agent",
		ToolName:  toolName,
		ToolInput: input,
		Content:   content,
	}
	r.append(callEvent)

	output := result.Result.EventOutput()
	rawObservation := result.Step.Observation
	toolError := cloneToolError(result.Result.Error)
	if redact {
		output = sensitiveToolResultRedaction
		rawObservation = ""
		if toolError != nil {
			toolError.Message = sensitiveToolResultRedaction
			toolError.Details = nil
		}
	}
	resultEvent := TaskEpisodeEvent{
		Type:           "tool_result",
		Role:           "agent",
		ToolName:       toolName,
		ToolInput:      input,
		Content:        output,
		RawObservation: rawObservation,
		IsError:        result.Result.IsError(),
		ToolError:      toolError,
	}
	if calls := result.Result.deviceCalls; len(calls) > 0 {
		if redactInput {
			calls = slices.Clone(calls)
			for i := range calls {
				calls[i].Input = deviceCLIOperationInput(calls[i].Tool, calls[i].Input)
			}
		}
		resultEvent.Metadata = map[string]any{"device_cli_calls": calls}
	}

	if len(result.Result.deviceFrame.ImageBytes) > 0 {
		if resultEvent.Metadata == nil {
			resultEvent.Metadata = make(map[string]any)
		}
		resultEvent.Metadata["has_screenshot"] = true
	}

	if result.Result.Duration > 0 {
		durationMs := result.Result.Duration.Milliseconds()
		resultEvent.DurationMs = &durationMs
	}
	r.append(resultEvent)
}

func (r *EpisodeRecorder) Finish(output string, metrics *RunMetrics, runErr error, tags []string, entities []string) TaskEpisode {
	if r == nil {
		return TaskEpisode{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now().UTC()
	episode := r.baseEpisodeLocked("active", now)
	episode.Outcome = TaskEpisodeOutcome{Success: runErr == nil, FinalAnswer: strings.TrimSpace(output)}
	episode.Tags = uniqueNonEmpty(tags)
	episode.Entities = uniqueNonEmpty(entities)
	if metrics != nil {
		episode.Extra = map[string]interface{}{
			"total_duration_ms": metrics.TotalDuration,
			"prompt_tokens":     metrics.PromptTokens,
			"completion_tokens": metrics.CompletionTokens,
			"total_tokens":      metrics.TotalTokens,
		}
		if metrics.FirstTokenTime > 0 {
			episode.Extra["first_token_time_ms"] = metrics.FirstTokenTime
		}
		if metrics.LLMCalls > 0 {
			episode.Extra["llm_calls"] = metrics.LLMCalls
			episode.Extra["usage_reported_calls"] = metrics.usageReportedCalls
			episode.Extra["llm_time_ms"] = metrics.LLMTimeMs
			episode.Extra["cost_reported_calls"] = metrics.costReportedCalls
		}
		if metrics.CostUSD != nil {
			episode.Extra["cost_usd"] = *metrics.CostUSD
			episode.Extra["cost_source"] = metrics.CostSource
		} else if calls := metrics.costReportedCalls + metrics.costFallbackCalls; calls > 0 {
			// Keep the history amount separate from the provider-only billing
			// field consumed by benchmark metrics.
			if total, ok := costMetricFloat(metrics.reportedCostUSD + metrics.fallbackCostUSD); ok {
				episode.Extra["history_cost_usd"] = total
				episode.Extra["history_cost_calls"] = calls
				if metrics.catalogCostCalls > 0 {
					episode.Extra["history_catalog_calls"] = metrics.catalogCostCalls
					episode.Extra["history_catalog_rates"] = strings.Join(metrics.catalogRates, "\n")
				}
			}
		}
		if metrics.CachedPromptTokens > 0 {
			episode.Extra["cached_prompt_tokens"] = metrics.CachedPromptTokens
		}
		if metrics.ReasoningTokens > 0 {
			episode.Extra["reasoning_tokens"] = metrics.ReasoningTokens
		}
		if metrics.ToolCount > 0 {
			episode.Extra["tool_count"] = metrics.ToolCount
		}
	}
	if runErr != nil {
		episode.Outcome.FailureReason = runErr.Error()
		episode.FailureCauses = []string{runErr.Error()}
	}
	for i := len(r.events) - 1; i >= 0; i-- {
		evt := r.events[i]
		if evt.Type == "verifier_decision" {
			episode.Outcome.VerifierReason = evt.Reason
			if evt.CanFinish != nil {
				// The last verifier decision is authoritative: a clean run that the
				// verifier rejected (can_finish=false) must not be stored as success,
				// otherwise it feeds wrong lessons back into memory.
				episode.Outcome.Success = runErr == nil && *evt.CanFinish
				if *evt.CanFinish && strings.TrimSpace(evt.Content) != "" {
					episode.Outcome.FinalAnswer = strings.TrimSpace(evt.Content)
				}
			}
			break
		}
	}
	episode.Outcome.FinalState = inferEpisodeFinalState(episode.Events)
	episode.DeviceScope = mergeEpisodeDeviceScope(episode.DeviceScope, episode.Events)
	if episode.Extra == nil {
		episode.Extra = make(map[string]interface{})
	}
	episode.Extra["last_tool_error"] = lastHistoryToolError(episode.Events)
	if errors.Is(runErr, context.Canceled) {
		episode.Extra["run_cancelled"] = true
	}
	return episode
}

func (r *EpisodeRecorder) append(event TaskEpisodeEvent) {
	r.mu.Lock()
	r.counter++
	now := time.Now().UTC()
	if event.EventID == "" {
		event.EventID = fmt.Sprintf("ep_evt_%s_%d", strconvTimeID(now), r.counter)
	}
	if event.Ts == "" {
		event.Ts = now.Format(time.RFC3339Nano)
	}
	r.events = append(r.events, event)
	store := r.store
	episode := r.baseEpisodeLocked("running", time.Time{})
	step := len(r.events)
	r.mu.Unlock()

	if store != nil {
		_ = store.AppendEpisodeEvent(context.Background(), episode, event, step)
	}
}

func (r *EpisodeRecorder) baseEpisodeLocked(status string, endedAt time.Time) TaskEpisode {
	episode := TaskEpisode{
		ID:                  r.id,
		TaskID:              r.request.TaskID,
		Status:              status,
		StartedAt:           r.startedAt.Format(time.RFC3339Nano),
		UserGoal:            strings.TrimSpace(r.request.Input),
		DeviceScope:         r.deviceScope(),
		RetrievedMemoryRefs: r.referencedMemoryIDsLocked(),
		Events:              append([]TaskEpisodeEvent(nil), r.events...),
	}
	if !r.request.TaskCreatedAt.IsZero() {
		episode.TaskCreatedAt = r.request.TaskCreatedAt.UTC().Format(time.RFC3339Nano)
	}
	if !endedAt.IsZero() {
		episode.EndedAt = endedAt.Format(time.RFC3339Nano)
	}
	return episode
}

// referencedMemoryIDsLocked returns memory IDs the agent actually recalled at
// runtime via recall tools. The caller must hold r.mu. Episode Memory
// consolidation prioritizes these records when checking updates and conflicts.
func (r *EpisodeRecorder) referencedMemoryIDsLocked() []string {
	return uniqueNonEmpty(r.recalledRefs)
}

// RecordMemoryRecall records long-term or device memory IDs that a recall tool
// surfaced to the agent during this run. The IDs become consolidation context
// after the Episode completes.
func (r *EpisodeRecorder) RecordMemoryRecall(memoryIDs []string) {
	if r == nil || len(memoryIDs) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recalledRefs = append(r.recalledRefs, memoryIDs...)
}

// setPriorUserTexts records the user's messages from the turns just before
// this run, so a request made in one turn still counts when the content it
// asked to keep arrives in the next.
func (r *EpisodeRecorder) setPriorUserTexts(texts []string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.priorUserTexts = append([]string(nil), texts...)
}

// UserTexts returns the user's words available to this run: the messages from
// the turns just before it, the original input, and any steer messages
// received while it was running. Memory writers use them to verify an explicit
// request instead of trusting the model's own claim.
func (r *EpisodeRecorder) UserTexts() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	texts := append([]string(nil), r.priorUserTexts...)
	texts = append(texts, r.request.Input)
	for _, event := range r.events {
		if event.Type == "steer" {
			texts = append(texts, event.Content)
		}
	}
	return texts
}

func (r *EpisodeRecorder) deviceScope() map[string]string {
	scope := map[string]string{}
	if deviceID := strings.TrimSpace(r.request.DeviceID); deviceID != "" {
		scope["device_id"] = deviceID
	}
	if r.request.CurrentHints.ScreenshotWidth > 0 && r.request.CurrentHints.ScreenshotHeight > 0 {
		scope["screen"] = fmt.Sprintf("%dx%d", r.request.CurrentHints.ScreenshotWidth, r.request.CurrentHints.ScreenshotHeight)
	}
	if language := strings.TrimSpace(r.request.CurrentHints.Language); language != "" {
		scope["language"] = language
	}
	if len(scope) == 0 {
		return nil
	}
	return scope
}

func mergeEpisodeDeviceScope(scope map[string]string, events []TaskEpisodeEvent) map[string]string {
	if len(scope) == 0 {
		scope = map[string]string{}
	}
	if _, ok := scope["screen"]; !ok {
		if screen := inferEpisodeScreen(events); screen != "" {
			scope["screen"] = screen
		}
	}
	if len(scope) == 0 {
		return nil
	}
	return scope
}

func (s *TaskEpisodeStore) AddEpisode(ctx context.Context, episode TaskEpisode) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return "", nil
	}
	defer s.lock()()

	now := time.Now().UTC()
	if strings.TrimSpace(episode.ID) == "" {
		episode.ID = newTaskEpisodeID(now)
	}
	if strings.TrimSpace(episode.Status) == "" {
		episode.Status = "active"
	}
	if strings.TrimSpace(episode.StartedAt) == "" {
		episode.StartedAt = now.Format(time.RFC3339Nano)
	}
	if strings.TrimSpace(episode.EndedAt) == "" {
		episode.EndedAt = now.Format(time.RFC3339Nano)
	}

	dir := s.episodeDir(episode)
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o755); err != nil {
		return "", fmt.Errorf("create episode dir: %w", err)
	}
	events := append([]TaskEpisodeEvent(nil), episode.Events...)
	for i := range events {
		if err := s.materializeEventArtifact(dir, &events[i], i+1); err != nil {
			return "", err
		}
	}
	if inferred := inferEpisodeFinalState(events); inferred != "" {
		episode.Outcome.FinalState = inferred
	}
	episode.Events = nil
	if err := writeYAMLAtomic(filepath.Join(dir, "episode.yaml"), episode); err != nil {
		return "", fmt.Errorf("write episode metadata: %w", err)
	}
	if err := writeEpisodeEventsJSONL(filepath.Join(dir, "events.jsonl"), events); err != nil {
		return "", err
	}
	if err := s.upsertIndexEntry(episode, dir, events); err != nil {
		return "", err
	}
	return episode.ID, nil
}

func (s *TaskEpisodeStore) StartEpisode(ctx context.Context, episode TaskEpisode) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return "", nil
	}
	defer s.lock()()

	now := time.Now().UTC()
	if strings.TrimSpace(episode.ID) == "" {
		episode.ID = newTaskEpisodeID(now)
	}
	if strings.TrimSpace(episode.Status) == "" {
		episode.Status = "running"
	}
	if strings.TrimSpace(episode.StartedAt) == "" {
		episode.StartedAt = now.Format(time.RFC3339Nano)
	}

	dir := s.episodeDir(episode)
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o755); err != nil {
		return "", fmt.Errorf("create episode dir: %w", err)
	}
	episode.Events = nil
	if err := writeYAMLAtomic(filepath.Join(dir, "episode.yaml"), episode); err != nil {
		return "", fmt.Errorf("write episode metadata: %w", err)
	}
	if err := writeEpisodeEventsJSONL(filepath.Join(dir, "events.jsonl"), nil); err != nil {
		return "", err
	}
	if err := s.upsertIndexEntry(episode, dir, nil); err != nil {
		return "", err
	}
	return episode.ID, nil
}

func (s *TaskEpisodeStore) AppendEpisodeEvent(ctx context.Context, episode TaskEpisode, event TaskEpisodeEvent, step int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" || strings.TrimSpace(episode.ID) == "" {
		return nil
	}
	defer s.lock()()

	if strings.TrimSpace(episode.Status) == "" {
		episode.Status = "running"
	}
	if strings.TrimSpace(episode.StartedAt) == "" {
		episode.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	dir := s.episodeDir(episode)
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o755); err != nil {
		return fmt.Errorf("create episode dir: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "episode.yaml")); os.IsNotExist(err) {
		episode.Events = nil
		if err := writeYAMLAtomic(filepath.Join(dir, "episode.yaml"), episode); err != nil {
			return fmt.Errorf("write episode metadata: %w", err)
		}
		if err := s.upsertIndexEntry(episode, dir, nil); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	if step <= 0 {
		step = 1
	}
	if err := s.materializeEventArtifact(dir, &event, step); err != nil {
		return err
	}
	event.RawObservation = ""
	file, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open episode events: %w", err)
	}
	defer file.Close()
	if err := json.NewEncoder(file).Encode(event); err != nil {
		return fmt.Errorf("append episode event: %w", err)
	}
	return nil
}

func (s *TaskEpisodeStore) MarkRunningEpisodesInterrupted(ctx context.Context, reason string) (int, error) {
	episodes, err := s.MarkRunningEpisodesInterruptedWithDetails(ctx, reason)
	return len(episodes), err
}

func (s *TaskEpisodeStore) MarkRunningEpisodesInterruptedWithDetails(ctx context.Context, reason string) ([]TaskEpisode, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return nil, nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "agent stopped before the task episode completed"
	}
	if _, err := os.Stat(s.indexPath()); os.IsNotExist(err) && !s.indexLogExists() {
		if err := s.RebuildIndex(ctx); err != nil {
			return nil, err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	defer s.lock()()

	index, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	changed := false
	var interrupted []TaskEpisode
	for i := range index.Episodes {
		entry := index.Episodes[i]
		if entry.Status != "running" {
			continue
		}
		path := filepath.Join(s.rootDir, entry.File)
		data, err := os.ReadFile(path)
		if err != nil {
			return interrupted, err
		}
		var episode TaskEpisode
		if err := yaml.Unmarshal(data, &episode); err != nil {
			return interrupted, err
		}
		episode.Status = "interrupted"
		episode.EndedAt = now
		episode.Outcome.Success = false
		if strings.TrimSpace(episode.Outcome.FailureReason) == "" {
			episode.Outcome.FailureReason = reason
		}
		if len(episode.FailureCauses) == 0 {
			episode.FailureCauses = []string{reason}
		}
		dir := filepath.Dir(path)
		eventsPath := filepath.Join(dir, "events.jsonl")
		var events []TaskEpisodeEvent
		if _, err := os.Stat(eventsPath); err == nil {
			events, _ = readEpisodeEvents(eventsPath)
		}
		record := episode
		record.Events = append([]TaskEpisodeEvent(nil), events...)
		episode.Events = nil
		if err := writeYAMLAtomic(path, episode); err != nil {
			return interrupted, err
		}
		index.Episodes[i] = s.indexEntryForEpisode(episode, dir, events)
		interrupted = append(interrupted, record)
		changed = true
	}
	// This runs once at startup, so it also folds the update log back into the
	// snapshot.
	if changed || s.indexLogExists() {
		index.UpdatedAt = now
		if err := s.writeIndex(index); err != nil {
			return interrupted, err
		}
	}
	return interrupted, nil
}

// ListRecent returns newest-first index summaries for debugging UIs. It reads
// the episode index only and never loads full event payloads.
func (s *TaskEpisodeStore) ListRecent(ctx context.Context, limit int) ([]episodeIndexEntry, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	index, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	entries := append([]episodeIndexEntry(nil), index.Episodes...)
	sort.SliceStable(entries, func(i, j int) bool {
		return episodeStartedAtNewer(entries[i], entries[j])
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// ListByTaskID returns chronological (oldest-first) index summaries for a
// specific background task ID without loading full event payloads.
func (s *TaskEpisodeStore) ListByTaskID(ctx context.Context, taskID string, limit int) ([]episodeIndexEntry, error) {
	entries, _, err := s.ListByTaskIDPage(ctx, taskID, 0, limit)
	return entries, err
}

// ListByTaskIDPage returns a chronological (oldest-first) page of index
// summaries for a specific background task ID along with whether more entries
// remain beyond offset+len(entries).
func (s *TaskEpisodeStore) ListByTaskIDPage(ctx context.Context, taskID string, offset, limit int) ([]episodeIndexEntry, bool, error) {
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	default:
	}
	taskID = strings.TrimSpace(taskID)
	if s == nil || s.rootDir == "" || taskID == "" {
		return nil, false, nil
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	index, err := s.loadIndex()
	if err != nil {
		return nil, false, err
	}
	entries := make([]episodeIndexEntry, 0)
	for _, entry := range index.Episodes {
		if entry.TaskID == taskID {
			entries = append(entries, entry)
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return episodeStartedAtNewer(entries[j], entries[i])
	})
	if offset >= len(entries) {
		return []episodeIndexEntry{}, false, nil
	}
	end := offset + limit
	hasMore := false
	if end < len(entries) {
		hasMore = true
	} else {
		end = len(entries)
	}
	return entries[offset:end], hasMore, nil
}

// parseEpisodeTimestamp parses episode index timestamps. Invalid values sort as
// the zero time so they fall behind valid entries instead of winning by string
// order when offsets differ (for example 11:00+02:00 vs 10:00Z).
func parseEpisodeTimestamp(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return ts
	}
	if ts, err := time.Parse(time.RFC3339, value); err == nil {
		return ts
	}
	return time.Time{}
}

func episodeStartedAtNewer(a, b episodeIndexEntry) bool {
	ta := parseEpisodeTimestamp(a.StartedAt)
	tb := parseEpisodeTimestamp(b.StartedAt)
	if !ta.Equal(tb) {
		return ta.After(tb)
	}
	return a.ID > b.ID
}

func (s *TaskEpisodeStore) Get(ctx context.Context, id string) (TaskEpisode, error) {
	select {
	case <-ctx.Done():
		return TaskEpisode{}, ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return TaskEpisode{}, fmt.Errorf("episode store is not configured")
	}
	index, err := s.loadIndex()
	if err != nil {
		return TaskEpisode{}, err
	}
	if episode, ok, err := s.getFromIndex(index, id); ok || err != nil {
		return episode, err
	}
	if err := s.RebuildIndex(ctx); err != nil {
		return TaskEpisode{}, err
	}
	index, err = s.loadIndex()
	if err != nil {
		return TaskEpisode{}, err
	}
	if episode, ok, err := s.getFromIndex(index, id); ok || err != nil {
		return episode, err
	}
	return TaskEpisode{}, fmt.Errorf("episode not found: %s", id)
}

func (s *TaskEpisodeStore) getFromIndex(index episodeIndex, id string) (TaskEpisode, bool, error) {
	for _, entry := range index.Episodes {
		if entry.ID != id {
			continue
		}
		episode, err := s.readEpisodeMetadata(entry)
		if err != nil {
			return TaskEpisode{}, true, err
		}
		if entry.EventsFile != "" {
			events, err := readEpisodeEvents(filepath.Join(s.rootDir, entry.EventsFile))
			if err != nil {
				return TaskEpisode{}, true, err
			}
			episode.Events = events
		}
		return episode, true, nil
	}
	return TaskEpisode{}, false, nil
}

func (s *TaskEpisodeStore) readEpisodeMetadata(entry episodeIndexEntry) (TaskEpisode, error) {
	data, err := os.ReadFile(filepath.Join(s.rootDir, entry.File))
	if err != nil {
		return TaskEpisode{}, err
	}
	var episode TaskEpisode
	err = yaml.Unmarshal(data, &episode)
	return episode, err
}

func (s *TaskEpisodeStore) RebuildIndex(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	if s == nil || s.rootDir == "" {
		return nil
	}
	defer s.lock()()

	var entries []episodeIndexEntry
	if _, err := os.Stat(s.rootDir); err != nil {
		if os.IsNotExist(err) {
			return s.writeIndex(episodeIndex{Version: 1, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)})
		}
		return err
	}
	err := filepath.WalkDir(s.rootDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != "episode.yaml" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var episode TaskEpisode
		if err := yaml.Unmarshal(data, &episode); err != nil {
			return fmt.Errorf("decode episode metadata %q: %w", path, err)
		}
		dir := filepath.Dir(path)
		eventsPath := filepath.Join(dir, "events.jsonl")
		var events []TaskEpisodeEvent
		if _, err := os.Stat(eventsPath); err == nil {
			events, _ = readEpisodeEvents(eventsPath)
		}
		entries = append(entries, s.indexEntryForEpisode(episode, dir, events))
		return nil
	})
	if err != nil {
		return err
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].StartedAt > entries[j].StartedAt
	})
	return s.writeIndex(episodeIndex{
		Version:   1,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Episodes:  entries,
	})
}

func (s *TaskEpisodeStore) episodeDir(episode TaskEpisode) string {
	year := "unknown"
	if parsed, err := time.Parse(time.RFC3339Nano, episode.StartedAt); err == nil {
		year = parsed.UTC().Format("2006")
	}
	return filepath.Join(s.rootDir, year, safePathName(episode.ID))
}

// EpisodeDirectory returns the on-disk directory for a committed episode.
func EpisodeDirectory(episodesRoot string, episode TaskEpisode) string {
	store := &TaskEpisodeStore{rootDir: episodesRoot}
	return store.episodeDir(episode)
}

func (s *TaskEpisodeStore) indexPath() string {
	return filepath.Join(s.rootDir, "index.yaml")
}

// indexLogPath is the append-only log of index entries written since the
// last snapshot. Starting and finishing a task appends one line here instead
// of rewriting index.yaml, so a task's cost does not grow with the number of
// stored Episodes. Startup and the retention cleaner fold it back into the
// snapshot.
func (s *TaskEpisodeStore) indexLogPath() string {
	return filepath.Join(s.rootDir, "index-log.jsonl")
}

func (s *TaskEpisodeStore) indexLogExists() bool {
	_, err := os.Stat(s.indexLogPath())
	return err == nil
}

// indexSignatures identifies the snapshot and the log on disk. A missing file
// has the zero signature.
func (s *TaskEpisodeStore) indexSignatures() (memoryFileSignature, memoryFileSignature, error) {
	signature, _, err := memoryFileSignatureForPath(s.indexPath())
	if err != nil {
		return memoryFileSignature{}, memoryFileSignature{}, fmt.Errorf("stat episode index: %w", err)
	}
	logSignature, _, err := memoryFileSignatureForPath(s.indexLogPath())
	if err != nil {
		return memoryFileSignature{}, memoryFileSignature{}, fmt.Errorf("stat episode index log: %w", err)
	}
	return signature, logSignature, nil
}

func (s *TaskEpisodeStore) loadIndex() (episodeIndex, error) {
	signature, logSignature, err := s.indexSignatures()
	if err != nil {
		return episodeIndex{}, err
	}
	if index, hit := s.cachedIndex(signature, logSignature); hit {
		return index, nil
	}
	index := episodeIndex{Version: 1, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	data, err := os.ReadFile(s.indexPath())
	if err != nil && !os.IsNotExist(err) {
		return episodeIndex{}, fmt.Errorf("read episode index: %w", err)
	}
	if err == nil {
		if err := yaml.Unmarshal(data, &index); err != nil {
			return episodeIndex{}, fmt.Errorf("decode episode index: %w", err)
		}
	}
	logID, entries, err := readEpisodeIndexLog(s.indexLogPath())
	if err != nil {
		return episodeIndex{}, err
	}
	if logID == "" || logID != index.AbsorbedLog {
		mergeEpisodeIndexEntries(&index, entries)
	}
	s.storeIndexCache(signature, logSignature, index)
	return cloneEpisodeIndex(index), nil
}

// episodeIndexTextLimit caps the user goal and summary kept in the index, in
// runes, so a pasted document does not bloat the index that startup, Episode
// Memory, and retention read. The full text stays in each episode's own
// episode.yaml, which Get reads.
const episodeIndexTextLimit = 300

func shortenEpisodeIndexEntry(entry episodeIndexEntry) episodeIndexEntry {
	entry.UserGoal = truncateForLog(entry.UserGoal, episodeIndexTextLimit)
	entry.Summary = truncateForLog(entry.Summary, episodeIndexTextLimit)
	return entry
}

// writeIndex replaces the snapshot with index, which must already include the
// update log, and then removes the log. The snapshot records the log's id
// first, so a crash before the removal does not replay entries it replaced.
func (s *TaskEpisodeStore) writeIndex(index episodeIndex) error {
	for i := range index.Episodes {
		index.Episodes[i] = shortenEpisodeIndexEntry(index.Episodes[i])
	}
	logID, _, err := readEpisodeIndexLog(s.indexLogPath())
	if err != nil {
		return err
	}
	index.AbsorbedLog = logID
	if err := writeYAMLAtomic(s.indexPath(), index); err != nil {
		return err
	}
	if err := os.Remove(s.indexLogPath()); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove episode index log: %w", err)
	}
	// Keep what was just written as the cache, so the next read does not parse
	// the file again. The signatures still detect writes from elsewhere.
	signature, logSignature, err := s.indexSignatures()
	if err != nil {
		s.invalidateIndexCache()
		return nil
	}
	s.storeIndexCache(signature, logSignature, index)
	return nil
}

func (s *TaskEpisodeStore) cachedIndex(signature, logSignature memoryFileSignature) (episodeIndex, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if !s.indexCache.valid || s.indexCache.signature != signature || s.indexCache.logSignature != logSignature {
		return episodeIndex{}, false
	}
	return cloneEpisodeIndex(s.indexCache.index), true
}

// taskHistoryAvailability only inspects the index. Keep the background-task
// poll from cloning the cached entries or reading individual task records.
func (s *TaskEpisodeStore) taskHistoryAvailability(active map[string]bool) *bool {
	if s == nil {
		available := false
		return &available
	}
	signature, logSignature, err := s.indexSignatures()
	if err != nil {
		return nil
	}
	s.cacheMu.Lock()
	if cached := s.indexCache; cached.valid && cached.signature == signature && cached.logSignature == logSignature {
		available := hasTaskHistory(cached.index, active)
		s.cacheMu.Unlock()
		return &available
	}
	s.cacheMu.Unlock()
	index, err := s.loadIndex()
	if err != nil {
		return nil
	}
	available := hasTaskHistory(index, active)
	return &available
}

func (s *TaskEpisodeStore) storeIndexCache(signature, logSignature memoryFileSignature, index episodeIndex) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.indexCache = taskEpisodeIndexCache{signature: signature, logSignature: logSignature, index: cloneEpisodeIndex(index), valid: true}
}

func (s *TaskEpisodeStore) invalidateIndexCache() {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.indexCache = taskEpisodeIndexCache{}
}

func cloneEpisodeIndex(index episodeIndex) episodeIndex {
	index.Episodes = cloneEpisodeIndexEntries(index.Episodes)
	return index
}

func cloneEpisodeIndexEntries(entries []episodeIndexEntry) []episodeIndexEntry {
	if len(entries) == 0 {
		return nil
	}
	cloned := make([]episodeIndexEntry, len(entries))
	for i, entry := range entries {
		cloned[i] = entry
		cloned[i].Tags = append([]string(nil), entry.Tags...)
		cloned[i].Entities = append([]string(nil), entry.Entities...)
	}
	return cloned
}

// upsertIndexEntry appends the episode's entry to the update log. The cached
// index is updated in place when it was current before the append, so neither
// this nor the next read parses the index again.
func (s *TaskEpisodeStore) upsertIndexEntry(episode TaskEpisode, dir string, events []TaskEpisodeEvent) error {
	entry := shortenEpisodeIndexEntry(s.indexEntryForEpisode(episode, dir, events))
	signature, before, err := s.indexSignatures()
	if err != nil {
		return err
	}
	if err := appendEpisodeIndexLog(s.indexLogPath(), entry); err != nil {
		return err
	}
	_, after, err := s.indexSignatures()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	cache := &s.indexCache
	if err != nil || !cache.valid || cache.signature != signature || cache.logSignature != before {
		*cache = taskEpisodeIndexCache{}
		return nil
	}
	mergeEpisodeIndexEntries(&cache.index, []episodeIndexEntry{entry})
	cache.logSignature = after
	return nil
}

// mergeEpisodeIndexEntries applies entries in order, a later entry replacing
// an earlier one with the same id, and keeps the newest episodes first.
func mergeEpisodeIndexEntries(index *episodeIndex, entries []episodeIndexEntry) {
	if len(entries) == 0 {
		return
	}
	positions := make(map[string]int, len(index.Episodes))
	for i, entry := range index.Episodes {
		positions[entry.ID] = i
	}
	for _, entry := range entries {
		if i, ok := positions[entry.ID]; ok {
			index.Episodes[i] = entry
			continue
		}
		positions[entry.ID] = len(index.Episodes)
		index.Episodes = append(index.Episodes, entry)
	}
	sort.SliceStable(index.Episodes, func(i, j int) bool {
		return index.Episodes[i].StartedAt > index.Episodes[j].StartedAt
	})
	index.Version = 1
	index.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
}

// episodeIndexLogLine is one line of the update log: the first line of a log
// carries only its id, every later line one index entry.
type episodeIndexLogLine struct {
	LogID string `json:"log_id,omitempty"`
	episodeIndexEntry
}

func appendEpisodeIndexLog(path string, entry episodeIndexEntry) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open episode index log: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat episode index log: %w", err)
	}
	var data []byte
	if info.Size() == 0 {
		header, err := json.Marshal(map[string]string{"log_id": "log_" + strconvTimeID(time.Now())})
		if err != nil {
			return err
		}
		data = append(header, '\n')
	} else {
		// A crash mid-append leaves a partial last line; start a fresh line so
		// this entry is not glued onto it.
		last := make([]byte, 1)
		if _, err := file.ReadAt(last, info.Size()-1); err != nil {
			return fmt.Errorf("read episode index log: %w", err)
		}
		if last[0] != '\n' {
			data = append(data, '\n')
		}
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encode episode index entry: %w", err)
	}
	data = append(append(data, line...), '\n')
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("append episode index log: %w", err)
	}
	return nil
}

// readEpisodeIndexLog returns the log's id and its entries in append order.
// Lines that do not decode, such as one cut short by a crash, are skipped:
// the episode's own directory still has the full record.
func readEpisodeIndexLog(path string) (string, []episodeIndexEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil
		}
		return "", nil, fmt.Errorf("read episode index log: %w", err)
	}
	var logID string
	var entries []episodeIndexEntry
	for _, raw := range strings.Split(string(data), "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var line episodeIndexLogLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			continue
		}
		if line.LogID != "" {
			if logID == "" {
				logID = line.LogID
			}
			continue
		}
		if line.ID != "" {
			entries = append(entries, line.episodeIndexEntry)
		}
	}
	return logID, entries, nil
}

func (s *TaskEpisodeStore) indexEntryForEpisode(episode TaskEpisode, dir string, events []TaskEpisodeEvent) episodeIndexEntry {
	relMeta, _ := filepath.Rel(s.rootDir, filepath.Join(dir, "episode.yaml"))
	relEvents := ""
	eventsPath := filepath.Join(dir, "events.jsonl")
	if _, err := os.Stat(eventsPath); err == nil {
		if rel, relErr := filepath.Rel(s.rootDir, eventsPath); relErr == nil {
			relEvents = filepath.ToSlash(rel)
		}
	}
	return episodeIndexEntry{
		ID:             episode.ID,
		TaskID:         episode.TaskID,
		HistoryHidden:  episode.HistoryHidden,
		HistoryCursor:  episode.HistoryCursor,
		File:           filepath.ToSlash(relMeta),
		EventsFile:     relEvents,
		Status:         episode.Status,
		UserGoal:       episode.UserGoal,
		Summary:        summarizeEpisodeForIndex(episode, events),
		Success:        episode.Outcome.Success,
		StartedAt:      episode.StartedAt,
		EndedAt:        episode.EndedAt,
		Tags:           append([]string(nil), episode.Tags...),
		Entities:       append([]string(nil), episode.Entities...),
		FailureReason:  episode.Outcome.FailureReason,
		VerifierReason: episode.Outcome.VerifierReason,
	}
}

func (s *TaskEpisodeStore) materializeEventArtifact(dir string, event *TaskEpisodeEvent, step int) error {
	raw := strings.TrimSpace(event.RawObservation)
	if raw == "" {
		return nil
	}
	var result postActionScreenshotResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil
	}
	if strings.TrimSpace(result.ScreenshotRef) != "" {
		event.ScreenshotRef = result.ScreenshotRef
		event.Observation = compactMaterializedScreenshotObservation(result)
		return nil
	}
	if result.Data == "" {
		return nil
	}
	imageBytes, err := base64.StdEncoding.DecodeString(result.Data)
	if err != nil || len(imageBytes) == 0 {
		return nil
	}
	format := strings.TrimSpace(result.Format)
	if format == "" {
		format = "jpeg"
	}
	name := fmt.Sprintf("step_%03d.%s", step, safePathName(format))
	rel := filepath.ToSlash(filepath.Join("artifacts", name))
	if err := os.WriteFile(filepath.Join(dir, rel), imageBytes, 0o644); err != nil {
		return fmt.Errorf("write episode artifact: %w", err)
	}
	event.ScreenshotRef = rel
	result.Format = format
	result.Size = len(imageBytes)
	result.Data = ""
	result.ScreenshotRef = rel
	event.Observation = compactMaterializedScreenshotObservation(result)
	return nil
}

func compactMaterializedScreenshotObservation(result postActionScreenshotResult) string {
	compact := map[string]interface{}{
		"width":          result.Width,
		"height":         result.Height,
		"format":         result.Format,
		"size":           result.Size,
		"screenshot_ref": result.ScreenshotRef,
	}
	if strings.TrimSpace(result.ActionOutput) != "" {
		compact["action_output"] = strings.TrimSpace(result.ActionOutput)
	}
	if result.Grounding != nil {
		compact["grounding"] = result.Grounding
	}
	data, _ := json.Marshal(compact)
	return string(data)
}

// isTruncatedJSONLineError reports whether err came from decoding a JSONL line
// that was cut short, which happens when a crash interrupts an append.
func isTruncatedJSONLineError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unexpected end of JSON input")
}

func writeEpisodeEventsJSONL(path string, events []TaskEpisodeEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open episode events: %w", err)
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	for _, event := range events {
		event.RawObservation = ""
		if err := encoder.Encode(event); err != nil {
			return fmt.Errorf("encode episode event: %w", err)
		}
	}
	return nil
}

func readEpisodeEvents(path string) ([]TaskEpisodeEvent, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var events []TaskEpisodeEvent
	validData := make([]byte, 0)
	repairedTruncatedTail := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0), 1<<20)
	validateRepairTail := func() error {
		for scanner.Scan() {
			tail := strings.TrimSpace(strings.TrimRight(scanner.Text(), "\x00"))
			if tail != "" {
				return fmt.Errorf("invalid data after truncated episode event tail")
			}
		}
		return scanner.Err()
	}
	for scanner.Scan() {
		rawLine := scanner.Text()
		if nulIndex := strings.IndexByte(rawLine, 0); nulIndex >= 0 {
			for index := nulIndex; index < len(rawLine); index++ {
				if rawLine[index] != 0 {
					return nil, fmt.Errorf("invalid NUL byte in episode event data")
				}
			}
			rawLine = rawLine[:nulIndex]
			repairedTruncatedTail = true
		}
		line := strings.TrimSpace(rawLine)
		if line == "" {
			if repairedTruncatedTail {
				if err := validateRepairTail(); err != nil {
					return nil, err
				}
				break
			}
			continue
		}
		var event TaskEpisodeEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			if isTruncatedJSONLineError(err) {
				repairedTruncatedTail = true
				if tailErr := validateRepairTail(); tailErr != nil {
					return nil, tailErr
				}
				break
			}
			return nil, err
		}
		validData = append(validData, line...)
		validData = append(validData, '\n')
		events = append(events, event)
		if repairedTruncatedTail {
			if err := validateRepairTail(); err != nil {
				return nil, err
			}
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if repairedTruncatedTail {
		_ = writeFileAtomic(path, validData, 0o644)
	}
	return events, nil
}

func summarizeEpisodeForIndex(episode TaskEpisode, events []TaskEpisodeEvent) string {
	var parts []string
	goal := strings.TrimSpace(episode.UserGoal)
	if goal != "" {
		parts = append(parts, "Goal: "+goal)
	}
	if tools := episodeToolSequence(events); len(tools) > 0 {
		parts = append(parts, "Path: "+strings.Join(tools, " -> "))
	}
	if episode.Outcome.Success {
		if final := strings.TrimSpace(episode.Outcome.FinalState); final != "" {
			parts = append(parts, "Outcome: success, "+final)
		} else {
			parts = append(parts, "Outcome: success")
		}
	} else {
		reason := strings.TrimSpace(episode.Outcome.FailureReason)
		if reason == "" {
			reason = firstNonEmptyString(episode.FailureCauses)
		}
		if reason != "" {
			parts = append(parts, "Outcome: failed, "+truncateForLog(reason, 160))
		} else {
			parts = append(parts, "Outcome: failed")
		}
	}
	return strings.Join(parts, ". ")
}

func inferEpisodeFinalState(events []TaskEpisodeEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		evt := events[i]
		if evt.Type == "tool_result" && strings.TrimSpace(evt.Observation) != "" {
			return compactEpisodeObservation(evt.Observation)
		}
	}
	return ""
}

func compactEpisodeObservation(observation string) string {
	observation = strings.TrimSpace(observation)
	if observation == "" {
		return ""
	}
	var result postActionScreenshotResult
	if err := json.Unmarshal([]byte(observation), &result); err == nil && result.Data != "" {
		format := strings.TrimSpace(result.Format)
		if format == "" {
			format = "jpeg"
		}
		compact := map[string]interface{}{
			"width":  result.Width,
			"height": result.Height,
			"format": format,
			"size":   result.Size,
		}
		if strings.TrimSpace(result.ActionOutput) != "" {
			compact["action_output"] = strings.TrimSpace(result.ActionOutput)
		}
		if result.Grounding != nil {
			compact["grounding"] = result.Grounding
		}
		data, _ := json.Marshal(compact)
		return string(data)
	}
	return compactToolObservation(observation)
}

func episodeToolSequence(events []TaskEpisodeEvent) []string {
	var tools []string
	for _, evt := range events {
		if evt.Type == runEventToolCall && strings.TrimSpace(evt.ToolName) != "" {
			tools = append(tools, evt.ToolName)
		}
	}
	return tools
}

func writeYAMLAtomic(path string, value interface{}) error {
	data, err := yaml.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode yaml: %w", err)
	}
	return writeFileAtomic(path, data, 0o644)
}

func safePathName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		switch r {
		case '-', '_', '.':
			return r
		default:
			return '_'
		}
	}, value)
	if safe == "" {
		return "unknown"
	}
	return safe
}

func firstNonEmptyString(values []string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
