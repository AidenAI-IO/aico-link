package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"aico-agent/internal/agent/agentpath"
	"aico-agent/internal/agent/compactor"
	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/speech"
	"aico-agent/internal/agent/statemanager"
	"aico-agent/internal/agent/tts"
	"aico-agent/internal/agenttask"
	"aico-agent/internal/logging"
	"aico-agent/internal/mcpclient"
	"aico-agent/internal/routines"
	"aico-agent/internal/stream"
	"aico-agent/internal/useragent"
	"aico-agent/internal/util"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/agents"
	"github.com/tmc/langchaingo/callbacks"
	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
	"github.com/tmc/langchaingo/schema"
	langtools "github.com/tmc/langchaingo/tools"
)

const (
	// Default safety ceilings for delegated Worker runs when neither the task
	// nor operator configuration sets an explicit bound. Steer messages reset
	// both budgets.
	defaultWorkerMaxIterations = 120
	defaultWorkerMaxSeconds    = 600.0
)

func effectiveMaxIterations(configured int) int {
	if configured <= 0 {
		return math.MaxInt
	}
	return configured
}

func effectiveWorkerMaxIterations(taskMax, configuredMax int) int {
	if taskMax > 0 {
		return taskMax
	}
	if configuredMax > 0 {
		return configuredMax
	}
	return defaultWorkerMaxIterations
}

func effectiveWorkerTerminationPolicy(cfg TerminationPolicyConfig, taskTimeout time.Duration) TerminationPolicyConfig {
	// The task manager already enforces explicit task timeouts, including
	// longer deadlines for background work.
	if cfg.enabled() && cfg.MaxSeconds == 0 && taskTimeout <= 0 {
		cfg.MaxSeconds = defaultWorkerMaxSeconds
	}
	return cfg
}

const (
	currentEnvironmentHintMaxAge      = 10 * time.Minute
	runtimeSessionEventPersistTimeout = 2 * time.Second
	runtimeTTSCloseTimeout            = 5 * time.Second
	runtimeEpisodeMaintenanceTimeout  = 10 * time.Second
	runtimeTelemetryDrainTimeout      = 35 * time.Second
	maxPublicToolResultRunes          = maxToolObservationRunes
)

type Runtime struct {
	executionFolder         string
	executionIdentity       string
	executionKind           agenttask.Kind
	userController          *useragent.Controller[RunRequest, RunResult]
	workerOperations        sync.RWMutex
	devicePermission        devicePermission
	activeClassicLease      *classicDeviceLease // scoped to the foreground loop under runGate
	workerSessionsMu        sync.Mutex
	workerSessions          map[string]*Runtime
	workerProgress          workerProgressStore
	workerCleanup           sync.WaitGroup
	workerTasks             *agenttask.Manager
	classicTaskTools        []langtools.Tool
	userConfigMu            sync.RWMutex
	userConversationID      string
	userEngineEpoch         atomic.Uint64
	classicTurns            atomic.Uint64
	userCapture             userSessionCapture
	config                  Config
	configReloadMu          sync.Mutex
	configOperations        sync.RWMutex
	pointerRecovery         coordinatePointerRecovery
	configPrepare           ConfigPrepareFunc
	configContextRotate     atomic.Bool
	configUserContextRotate atomic.Bool
	configPromptRefresh     atomic.Bool
	configStatusMu          sync.Mutex
	configStatus            ConfigApplyStatus
	configPending           *Config
	configSequence          uint64
	configWorkerRunning     bool
	configClosed            bool
	configWorkerWG          sync.WaitGroup
	configWorkerCancel      context.CancelFunc
	configMu                sync.RWMutex
	models                  model.Model
	memories                *MemoryManager
	taskManagerMu           sync.Mutex
	taskManager             *agenttask.Manager
	tools                   *ToolSet
	mcpClients              *mcpclient.Manager
	skills                  *SkillManager
	skillsReloadMu          sync.Mutex
	skillsDirty             bool
	runGateInit             sync.Once
	mergeWorker             *MergeWorker
	logger                  *Logger
	profileDebouncer        *ProfileDebouncer
	waitForWakeup           *WaitForWakeupController
	voiceNotifications      *VoiceNotificationManager
	memoryPlane             MemoryPlane
	sessionManager          SessionManager
	contextManager          *contextmanager.ContextManager
	stateManager            *statemanager.StateManager
	runtimeID               string
	telemetrySessionID      string
	runGate                 chan struct{}
	preemptMu               sync.Mutex
	activeCancel            context.CancelCauseFunc
	pendingSessionClears    int // guarded by preemptMu
	preemptHooks            []func()
	lastPreemptTime         time.Time
	userContextResetHook    func(context.Context) error
	userContextResetGen     uint64
	storage                 *StorageManager
	screenState             *screen.ScreenState
	deviceCLIFocus          deviceCLIFocusMemory
	waitReference           atomic.Pointer[waitReference]
	phoneBridge             *PhoneBridge
	storageMonitor          *StorageMonitor
	ttsManager              *tts.ProviderManager
	ttsManagerOnce          sync.Once
	speakerModels           speakerResidency
	episodeMaintenance      asyncRuntimeWork
	utgReflectionRunning    atomic.Bool
	telemetryExports        asyncRuntimeWork
	episodeMemoryInitErr    error
	routines                *routines.Manager
	proactiveFeedMu         sync.Mutex
	proactiveFeed           *proactiveFeedService
	proactiveFeedListeners  []func()

	// turnDecisionWorkerDone, when set by a test before any turn, runs after
	// a turn decision worker has sent its result and cancelled its context.
	turnDecisionWorkerDone func()
}

// ConfigSnapshot returns an immutable copy of the currently active runtime
// configuration. Callers must use this accessor instead of reading config
// directly so an internal reload cannot race request goroutines.
func (r *Runtime) ConfigSnapshot() Config {
	if r == nil {
		return Config{}
	}
	r.configMu.RLock()
	defer r.configMu.RUnlock()
	return r.config
}

type asyncRuntimeWork struct {
	mu      sync.Mutex
	wg      sync.WaitGroup
	closing bool
	ctx     context.Context
	cancel  context.CancelFunc
}

type RunRequest struct {
	realtimeEventHandler func(context.Context, RealtimeChatEvent)
	// Scheduled work waits for the current run and retains its conversation.
	WaitForIdle       bool
	ResumeSessionID   string
	Input             string
	Attachments       []InputAttachment
	Turn              TurnInput
	EpisodeID         string
	RequestID         string
	RuntimeContext    string
	DeviceEnvironment *PhoneEnvironment
	StreamWriter      io.Writer
	MaxTokens         int
	EventHandler      func(RunEvent)
	// LiveActivityEventHandler receives display-only updates for nested device actions.
	LiveActivityEventHandler func(RunEvent)
	// StreamSink receives typed v2 events in addition to the legacy event
	// handler. It is optional so existing callers retain their current output.
	StreamSink  stream.EventSink
	StreamScope stream.EventScope
	// TaskCreatedAt includes time spent in the background task queue.
	TaskCreatedAt time.Time
	// OnRunActive runs after the previous run and its resources have been
	// preempted and this run owns the runtime gate. Callers can register
	// request-scoped output here without that output being interrupted by this
	// run's own startup preemption.
	OnRunActive func(context.Context)
	// OnRunComplete runs when the run has returned but still owns the runtime
	// gate, so the latest turn in the context is still this run's: the next
	// run appends its input only after it takes the gate.
	OnRunComplete func()
	SteerProvider func(context.Context) (RunSteerMessage, bool)
	// FinalSteerProvider is called at terminal executor boundaries. It should
	// atomically consume one last pending steer if available; otherwise it should
	// close the request's steer acceptance window.
	FinalSteerProvider func(context.Context) (RunSteerMessage, bool)
	// SteerInterrupt signals that the current run should pause before scheduling
	// more model/tool work while an out-of-band steering input is being captured.
	SteerInterrupt func() <-chan struct{}
	// SteerWaiter waits for the out-of-band steering capture to resolve. ok=false
	// means the interruption produced no usable input and the run may continue.
	SteerWaiter func(context.Context) (RunSteerMessage, bool, error)
	// AsyncEpisodeMaintenance keeps the episode trace write synchronous but moves
	// lesson extraction and referenced-memory maintenance off the response path.
	AsyncEpisodeMaintenance bool
	// Worker supplies the complete definition of an isolated queued task.
	Worker *agenttask.Request `json:"-"`
	// FreshConversation starts the run in a conversation that keeps only the
	// system message, so a background task does not carry earlier tasks.
	FreshConversation bool
	onWorkerTurn      func(workerProgressTurn)
	// deferredRecall yields the turn's memory recall after a planned launch.
	// It runs while the app opens instead of delaying the first input.
	deferredRecall func() string
}

type RunResult struct {
	Output                 string      `json:"output"`
	EpisodeID              string      `json:"episode_id,omitempty"`
	Metrics                *RunMetrics `json:"metrics,omitempty"`
	WaitForWakeupRequested bool        `json:"wait_for_wakeup_requested,omitempty"`
	WaitForWakeupReason    string      `json:"wait_for_wakeup_reason,omitempty"`
	// Deprecated: use WaitForWakeupRequested.
	SleepRequested bool `json:"sleep_requested,omitempty"`
	// Deprecated: use WaitForWakeupReason.
	SleepReason      string `json:"sleep_reason,omitempty"`
	SpeechStreamed   bool   `json:"-"`
	speechGeneration uint64
	Preempted        bool         `json:"preempted,omitempty"`
	TurnFailure      *TurnFailure `json:"-"`
}

func canonicalTurnInputFromRunRequest(req RunRequest) TurnInput {
	turn := normalizeTurnInput(req.Turn)
	if turn.InputText == "" && turn.Modality == TurnModalityText && len(turn.Attachments) == 0 && len(turn.Artifacts) == 0 && len(turn.TelemetryEvents) == 0 && turn.Transcript == "" && turn.OriginalText == "" {
		return NewTextTurnInput(req.Input, req.Attachments)
	}
	if len(turn.Attachments) == 0 && len(req.Attachments) > 0 {
		turn.Attachments = cloneInputAttachments(req.Attachments)
	}
	if turn.OriginalText == "" {
		turn.OriginalText = strings.TrimSpace(req.Input)
	}
	if turn.InputText == "" {
		turn.InputText = normalizeRunInput(req.Input, turn.Attachments)
	}
	return normalizeTurnInput(turn)
}

func episodeStartTimeWithEvents(fallback time.Time, events []TaskEpisodeEvent) time.Time {
	start := fallback
	for _, event := range events {
		eventTime, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(event.Ts))
		if err != nil || eventTime.IsZero() {
			continue
		}
		eventTime = eventTime.UTC()
		if start.IsZero() || eventTime.Before(start) {
			start = eventTime
		}
	}
	return start
}

func recordPreRunEpisodeEvents(recorder *EpisodeRecorder, events []TaskEpisodeEvent) {
	if recorder == nil {
		return
	}
	for _, event := range events {
		recorder.RecordEvent(event)
	}
}

func (r RunResult) SpokenText() string {
	return speech.BuildText(r.Output)
}

// SpokenTextForConfig is the final speech for a run. The tagged block is the
// spoken form the model chose. A response with no tag at all broke the leading
// block protocol; its visible text would otherwise play nothing while the UI
// shows it, so a short spoken form is derived instead. An explicit empty block
// stays silent.
func (r RunResult) SpokenTextForConfig(cfg Config) string {
	if r.WaitForWakeupRequested {
		return ""
	}
	if spoken := speech.BuildText(r.Output); spoken != "" || speech.HasTag(r.Output) {
		return spoken
	}
	fallback := speech.FallbackText(r.Output)
	if fallback != "" {
		logging.Warnf("agent", "tts", "Response has no <tts> block; speaking a short fallback (%d chars)", utf8.RuneCountInString(fallback))
	}
	return fallback
}

type RunSteerMessage struct {
	ID        string    `json:"id,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

type RunMetrics struct {
	TotalDuration    float64 `json:"total_duration_ms"`
	PromptTokens     int     `json:"prompt_tokens,omitempty"`
	CompletionTokens int     `json:"completion_tokens,omitempty"`
	TotalTokens      int     `json:"total_tokens,omitempty"`
	ReasoningTokens  int     `json:"reasoning_tokens,omitempty"`
	ContextWindow    int     `json:"context_window,omitempty"`
	FirstTokenTime   float64 `json:"first_token_time_ms,omitempty"`
	ToolCount        int     `json:"tool_count,omitempty"`
	// Model calls include compaction and failed calls made by the run's wrapper.
	LLMCalls           int      `json:"llm_calls,omitempty"`
	LLMTimeMs          float64  `json:"llm_time_ms,omitempty"`
	CostUSD            *float64 `json:"cost_usd,omitempty"`
	CostSource         string   `json:"cost_source,omitempty"`
	usageReportedCalls int
	costReportedCalls  int
	reportedCostUSD    float64
	costFallbackCalls  int
	fallbackCostUSD    float64
	catalogCostCalls   int
	catalogRates       []string
	// CachedPromptTokens accumulates provider-reported cached prompt tokens
	// (usage.prompt_tokens_details.cached_tokens) across the run. The prompt-cache
	// hit rate is CachedPromptTokens / PromptTokens.
	CachedPromptTokens int `json:"cached_prompt_tokens,omitempty"`
	// LastPromptTokens holds the largest single prompt-token count in the run.
	// PromptTokens/CompletionTokens/TotalTokens accumulate across model calls in
	// a single run, but the compression heuristic needs the size of one prompt
	// relative to the context window, not the cumulative sum.
	LastPromptTokens int `json:"-"`
}

// CacheHitRate returns the prompt-cache hit ratio in [0,1]: cached prompt tokens
// over total prompt tokens. It returns 0 when no prompt tokens were recorded.
func (m *RunMetrics) CacheHitRate() float64 {
	if m == nil || m.PromptTokens <= 0 {
		return 0
	}
	rate := float64(m.CachedPromptTokens) / float64(m.PromptTokens)
	if rate < 0 {
		return 0
	}
	if rate > 1 {
		return 1
	}
	return rate
}

const (
	runEventToolCall               = "tool_call"
	runEventSTTTranscription       = "stt_transcription"
	runEventVoicePromptSound       = "voice_prompt_sound"
	runEventTTSStreamPreopen       = "tts_stream_preopen"
	runEventMemoryRetrieve         = "memory_retrieve"
	runEventSessionBegin           = "session_begin"
	runEventIterationStart         = "iteration_start"
	runEventIterationEnd           = "iteration_end"
	runEventLoopGuardStop          = "loop_guard_stop"
	runEventToolResultContext      = "tool_result_context"
	runEventContextBudget          = "context_budget"
	runEventHistoricalContextPrune = "historical_context_prune"
	runEventConversationCompaction = "conversation_compaction"
	runEventModelRequestFailure    = "model_request_failure"
	runEventReasoningDelta         = "reasoning_delta"
	runEventReasoningReset         = "reasoning_reset"
	runEventToolProgress           = "tool_progress"
	// runEventModelTurnStart marks a model request starting; it only drives
	// the Live Activity and is not a public chat message.
	runEventModelTurnStart = "model_turn_start"
)

func historicalPruneEvent(stats compactor.HistoricalPruneStats, changed bool, err error, reason string) TaskEpisodeEvent {
	metadata := map[string]interface{}{
		"historical_states_dropped":          stats.HistoricalStatesDropped,
		"historical_tool_results_pruned":     stats.HistoricalToolResultsPruned,
		"current_turn_states_dropped":        stats.CurrentTurnStatesDropped,
		"current_turn_tool_exchanges_pruned": stats.CurrentTurnToolExchangesPruned,
		"tokens_before":                      stats.TokensBefore,
		"tokens_after":                       stats.TokensAfter,
		"changed":                            changed,
		"success":                            err == nil,
	}
	if reason != "" {
		metadata["reason"] = reason
	}
	return TaskEpisodeEvent{Type: runEventHistoricalContextPrune, Metadata: metadata}
}

func contextCompactionEvent(stats compactor.CompactionStats, compacted bool, err error, reason string) TaskEpisodeEvent {
	metadata := map[string]interface{}{
		"tokens_before":                 stats.TokensBefore,
		"tokens_after":                  stats.TokensAfter,
		"conversation_summary_required": stats.ConversationSummaryRequired,
		"compacted":                     compacted,
		"success":                       err == nil,
	}
	if reason != "" {
		metadata["reason"] = reason
	}
	return TaskEpisodeEvent{Type: runEventConversationCompaction, Metadata: metadata}
}

type RunEvent struct {
	Type             string          `json:"type"`
	Role             string          `json:"role,omitempty"`
	EpisodeID        string          `json:"episode_id,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	ToolInput        string          `json:"tool_input,omitempty"`
	ToolStatus       string          `json:"tool_status,omitempty"`
	ProgressKey      string          `json:"progress_key,omitempty"`
	ObservingScreen  bool            `json:"observing_screen,omitempty"`
	Content          string          `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	SpeechEligible   bool            `json:"speech_eligible,omitempty"`
	Timestamp        time.Time       `json:"timestamp"`
	IsError          bool            `json:"is_error,omitempty"`
	ToolError        *ToolError      `json:"tool_error,omitempty"`
	Usage            *messages.Usage `json:"usage,omitempty"`

	liveActivityHandled bool
}

// ContextWindowFn returns the active model's spec. It is called on demand so a
// model swap takes effect without a restart. Implementations return a zero
// ContextWindow when the window is unknown; callers then fall back to the
// yaml-configured default.
type ContextWindowFn func() model.ModelSpec

type usageTrackingModel struct {
	inner           model.Model
	metrics         *RunMetrics
	promptCapture   *telemetryPromptCapture
	contextWindowFn ContextWindowFn
	catalogEstimate func(map[string]any) (catalogPriceEstimate, bool)
}

func newTrackedModel(inner model.Model, cfg ModelConfig, metrics *RunMetrics, capture *telemetryPromptCapture) *usageTrackingModel {
	tracked := &usageTrackingModel{inner: inner, metrics: metrics, promptCapture: capture}
	if inner != nil {
		tracked.contextWindowFn = inner.Spec
	}
	if manager, ok := inner.(*ModelManager); ok {
		key := modelsDevPriceKeyForConfig(cfg)
		if key.provider != "" && key.model != "" {
			manager.startModelsDevCatalog(manager.modelsDevEndpoint())
			tracked.catalogEstimate = func(info map[string]any) (catalogPriceEstimate, bool) {
				return key.estimateUsage(manager.cachedModelsDevCatalog(), info)
			}
		}
	}
	return tracked
}

// newTrackedFastHelperModel wraps the adaptive low-thinking helper model with
// the current run's token/latency/price tracking for read-only single-step
// verification turns. Because *adaptiveFastHelper does not implement
// GenerateContentFromMessageList, usageTrackingModel exposes only the standard
// transcript and never replays main-model continuation IDs or reasoning items.
func newTrackedFastHelperModel(main model.Model, metrics *RunMetrics, capture *telemetryPromptCapture) llms.Model {
	fast := configuredAdaptiveFastHelper(main)
	if fast == nil {
		return nil
	}
	tracked := &usageTrackingModel{
		inner:           fast,
		metrics:         metrics,
		promptCapture:   capture,
		contextWindowFn: fast.Spec,
	}
	if manager := fast.currentManager(); manager != nil {
		key := modelsDevPriceKeyForConfig(fast.base)
		if key.provider != "" && key.model != "" {
			manager.startModelsDevCatalog(manager.modelsDevEndpoint())
			tracked.catalogEstimate = func(info map[string]any) (catalogPriceEstimate, bool) {
				return key.estimateUsage(manager.cachedModelsDevCatalog(), info)
			}
		}
	}
	return tracked
}

// Local summaries are workflow calls. Keep the run's accounting and prompt
// capture, but use the helper's prices. The loop still budgets for its own model.
func newRunCompactor(cfg Config, main, tracked model.Model, metrics *RunMetrics, capture *telemetryPromptCapture) *compactor.Compactor {
	if helper := configuredHelper(main); helper != nil {
		tracked = newTrackedModel(helper, helper.config, metrics, capture)
	}
	c := compactor.NewCompactor(compactor.DefaultProtectRule, tracked)
	if location, _, err := loadConfiguredTimezone(cfg.TimezoneOrDefault()); err == nil {
		c.Location = location
	}
	return c
}

func (m *usageTrackingModel) CallOptions() []chains.ChainCallOption { return m.inner.CallOptions() }

func (m *usageTrackingModel) Spec() model.ModelSpec {
	if m == nil || m.inner == nil {
		return model.ModelSpec{}
	}
	spec := m.inner.Spec()
	if spec.ContextWindow <= 0 {
		spec.ContextWindow = m.contextWindow()
	}
	return spec
}

func (m *usageTrackingModel) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	startedAt := time.Now()
	res, err := m.inner.GenerateContent(ctx, messages, options...)
	m.recordCallMetrics(res, startedAt)
	if err == nil && recordUsageMetrics(m.metrics, res) {
		m.metrics.usageReportedCalls++
	}
	if m.promptCapture != nil {
		m.promptCapture.Record(ctx, startedAt, time.Now(), messages, options, res, err, m.contextWindow())
	}
	return res, err
}

// GenerateContentFromMessageList forwards provider-specific persisted context
// through the usage wrapper. Responses models use this to replay opaque
// reasoning items when store=false; ordinary models retain the standard path.
func (m *usageTrackingModel) GenerateContentFromMessageList(ctx context.Context, messageList []messages.Message, options ...llms.CallOption) (*llms.ContentResponse, error) {
	inner, ok := m.inner.(interface {
		GenerateContentFromMessageList(context.Context, []messages.Message, ...llms.CallOption) (*llms.ContentResponse, error)
	})
	if !ok {
		return m.GenerateContent(ctx, messages.ConvertMessageList(messageList), options...)
	}

	startedAt := time.Now()
	res, err := inner.GenerateContentFromMessageList(ctx, messageList, options...)
	m.recordCallMetrics(res, startedAt)
	if err == nil && recordUsageMetrics(m.metrics, res) {
		m.metrics.usageReportedCalls++
	}
	if m.promptCapture != nil {
		m.promptCapture.Record(ctx, startedAt, time.Now(), messages.ConvertMessageList(messageList), options, res, err, m.contextWindow())
	}
	return res, err
}

func (m *usageTrackingModel) recordCallMetrics(res *llms.ContentResponse, startedAt time.Time) {
	if !recordModelCallMetrics(m.metrics, res, startedAt) || m.catalogEstimate == nil ||
		res == nil || len(res.Choices) == 0 || res.Choices[0] == nil {
		return
	}
	if estimate, ok := m.catalogEstimate(res.Choices[0].GenerationInfo); ok {
		m.metrics.costFallbackCalls++
		m.metrics.fallbackCostUSD += estimate.usd
		m.metrics.catalogCostCalls++
		if !slices.Contains(m.metrics.catalogRates, estimate.rate) {
			m.metrics.catalogRates = append(m.metrics.catalogRates, estimate.rate)
		}
	}
}

func (m *usageTrackingModel) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	startedAt := time.Now()
	out, err := m.inner.Call(ctx, prompt, options...)
	// The text-only API does not expose provider usage or cost.
	recordModelCallMetrics(m.metrics, nil, startedAt)
	if m.promptCapture != nil {
		res := &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: out}}}
		m.promptCapture.Record(ctx, startedAt, time.Now(), []llms.MessageContent{{
			Role:  llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{llms.TextPart(prompt)},
		}}, options, res, err, m.contextWindow())
	}
	return out, err
}

func (m *usageTrackingModel) contextWindow() int {
	if m == nil {
		return 0
	}
	if m.contextWindowFn != nil {
		if spec := m.contextWindowFn(); spec.ContextWindow > 0 {
			return spec.ContextWindow
		}
	}
	if m.metrics != nil {
		return m.metrics.ContextWindow
	}
	return 0
}

func NewRuntime(cfg Config) (*Runtime, error) {
	return newRuntime(cfg, nil)
}

func newRuntime(cfg Config, initializeForeground func(*Runtime) error) (*Runtime, error) {
	var mergeNeeded []SkillMergeJob

	// Sync bundled skills into user directory before loading
	if cfg.BundledSkillsDir != "" && cfg.ConfigDir != "" {
		report, err := SyncBundledSkills(context.Background(), SkillSyncOptions{
			ConfigDir:        cfg.ConfigDir,
			BundledSkillsDir: cfg.BundledSkillsDir,
			MergeModel:       cfg.SkillMergeModel,
			Quiet:            false,
		})
		if err != nil {
			logging.Warnf("agent", "skill_sync", "sync failed (non-fatal): %v", err)
		} else {
			mergeNeeded = report.MergeNeeded
		}
	}
	if cfg.ConfigDir != "" {
		skillsDir := filepath.Join(cfg.ConfigDir, "skills")
		if info, err := os.Stat(skillsDir); err == nil && info.IsDir() {
			cfg.SkillsDirs = []string{skillsDir}
		}
	}

	// Load skills from configured directories
	var skillIndex *SkillIndex
	var err error

	if len(cfg.SkillsDirs) > 0 {
		skillIndex, err = LoadSkillsFromDirs(cfg.SkillsDirs)
		if err != nil {
			return nil, fmt.Errorf("load skills: %w", err)
		}
	} else {
		skillIndex = NewSkillIndex()
	}

	// Create logger if ConfigDir is set
	var logger *Logger
	if cfg.ConfigDir != "" {
		logger, err = NewLogger(cfg.ConfigDir, cfg.Log.LLMHTTPRetentionDaysOrDefault(), cfg.Log.LevelOrDefault())
		if err != nil {
			return nil, fmt.Errorf("create logger: %w", err)
		}
		logger.Info("Agent runtime initialized with config from %s", cfg.ConfigDir)
	}

	memoryDir := ""
	if cfg.ConfigDir != "" {
		memoryDir = filepath.Join(cfg.ConfigDir, "memory")
	}

	waitForWakeupController := NewWaitForWakeupController()
	proxy := ProxyConfigFromEnvironment()
	if err := proxy.Validate(); err != nil {
		return nil, fmt.Errorf("proxy environment: %w", err)
	}
	screenState := &screen.ScreenState{}
	toolOptions := []BuiltinToolSetOption{
		WithScreenState(screenState),
		WithWaitForWakeupController(waitForWakeupController),
		WithScreenStableDefaults(cfg.ScreenStableDefaults()),
	}
	pythonErr := prepareManagedPythonPaths(managedPythonRoot, managedPythonTmp)
	if pythonErr != nil {
		if logger != nil {
			logger.Warn("managed python environment unavailable: %v", pythonErr)
		} else {
			logging.Warnf("agent", "runtime", "managed python environment unavailable: %v", pythonErr)
		}
	} else {
		toolOptions = append(toolOptions, WithShellTemporaryDirectory(managedPythonTmp))
	}
	toolSet := NewBuiltinToolSetFromConfig(
		cfg,
		proxy,
		toolOptions...,
	)
	extractionCfg := LoadMemoryExtractionConfig(cfg.ConfigDir)
	modelManagerOptions := []ModelManagerOption{}
	if cfg.ConfigDir != "" {
		modelManagerOptions = append(modelManagerOptions, WithProviderModelMetadataCachePath(filepath.Join(cfg.ConfigDir, "cache", "provider_model_metadata.json")))
		if cfg.Model.LogRawHTTP {
			modelManagerOptions = append(modelManagerOptions, WithLLMRawHTTPLogDir(filepath.Join(cfg.ConfigDir, "log")))
		}
	}
	modelManager := NewModelManager(cfg.Model, proxy, modelManagerOptions...)
	modelManager.prefetchProviderModelSpecIfNeeded()
	profileFn := buildLLMProfileFn(modelManager)

	longTermDir := ""
	if memoryDir != "" {
		longTermDir = filepath.Join(memoryDir, "long_term")
	}
	var debouncer *ProfileDebouncer
	var longTermStore *LongTermMemoryStore
	if longTermDir != "" {
		longTermStore = NewLongTermMemoryStore(longTermDir, WithLifecycleDir(filepath.Join(memoryDir, "lifecycle")), WithStoreProfileFn(profileFn))
		debouncer = NewProfileDebouncer(longTermStore.RegenerateProfileMD, 60*time.Second, logger)
		longTermStore.setProfileDebouncer(debouncer)
	}

	toolSet.RegisterMemoryTools(cfg.ConfigDir, memoryDir, longTermStore)
	toolSet.RegisterEnterTextTool(modelManager, nil) // deviceTypeFn set after runtime construction

	rt := newRuntimeWithDeps(cfg, modelManager, NewMemoryManager(memoryDir, WithExtractionConfig(extractionCfg), WithProfileFn(profileFn), WithMemoryProfileDebouncer(debouncer), WithLongTermMemoryStore(longTermStore), WithMemoryLogger(logger)), toolSet, skillIndex)

	// A tool can read a newly installed skill before the next run starts.
	if cfg.ConfigDir != "" {
		skillsDir := filepath.Join(cfg.ConfigDir, "skills")
		manifestPath := filepath.Join(cfg.ConfigDir, "skill-state", ".bundled_manifest.json")
		toolSet.registerSkillTools(skillsDir, manifestPath, rt.deviceTypeFromState, rt.lookupSkill, rt.MarkSkillsDirty)
	}
	rt.logger = logger
	rt.profileDebouncer = debouncer
	rt.waitForWakeup = waitForWakeupController
	rt.storageMonitor = newRuntimeStorageMonitor(cfg, logger, rt.executionSessionFolder)
	rt.SetVoiceNotificationSink(rt.VoiceNotificationSink())
	modelManager.SetStorageMonitor(rt.storageMonitor)
	if rt.memories != nil {
		rt.memories.SetStorageMonitor(rt.storageMonitor)
	}

	// Log runtime start marker.
	if logger != nil {
		logger.Info("[runtime] started: runtime_id=%s", rt.runtimeID)
	}

	if len(mergeNeeded) > 0 && cfg.SkillMergeModel != nil {
		manifestPath := filepath.Join(cfg.ConfigDir, "skill-state", ".bundled_manifest.json")
		worker := NewMergeWorker(cfg.SkillMergeModel, manifestPath)
		worker.onSuccess = func(SkillMergeJob) {
			rt.MarkSkillsDirty()
		}
		worker.Enqueue(mergeNeeded)
		worker.Start(context.Background())
		rt.mergeWorker = worker
	}

	if plane, ok := rt.memoryPlane.(*FilesystemMemoryPlane); ok && plane != nil {
		plane.logger = logger
	} else {
		rt.installMemoryPlane(NewFilesystemMemoryPlane(memoryDir, extractionCfg, logger, WithMemoryPlaneLongTermStore(longTermStore)))
		rt.markInterruptedEpisodesBestEffort()
	}
	if plane, ok := rt.memoryPlane.(*FilesystemMemoryPlane); ok && plane != nil {
		plane.SetStorageWriteGate(rt.storageMonitor)
	}

	// Config Web owns SD-card hardware and publishes a state mirror. Agent only
	// consumes that mirror for read-path routing, so the two processes never
	// race mounts, formats, ejections, or migrations.
	rt.storage = NewStorageStateView(cfg.Storage, defaultStorageStatePath, logger)

	rt.screenState = screenState

	// An ADB environment bridge handles screen and input, but the benchmark App
	// can connect directly to this Agent for Phone Bridge commands.
	endpoint := strings.TrimSpace(cfg.EnvironmentBridge.Endpoint)
	if cfg.EnvironmentBridge.Enabled && endpoint != "" && !cfg.EnvironmentBridge.LocalPhoneBridge {
		rt.phoneBridge = NewPhoneBridgeProxy(
			endpoint,
			cfg.EnvironmentBridge.BenchmarkTaskID,
			logger,
		)
		if logger != nil {
			logger.Info("phone-bridge: proxy mode enabled, endpoint=%s", endpoint)
		}
	} else {
		rt.phoneBridge = NewPhoneBridge(logger)
		if cfg.ConfigDir != "" {
			if err := rt.phoneBridge.UseCompanionFactsFile(filepath.Join(cfg.ConfigDir, "phone-bridge", "companion.json")); err != nil && logger != nil {
				logger.Warn("phone-bridge: restore companion facts: %v", err)
			}
		}
	}
	rt.phoneBridge.SetConfiguredPlatform(cfg.DevicePlatformOrDefault())
	rt.stateManager.RegisterUpdater(rt.phoneBridge)
	if cfg.ConfigDir != "" {
		manager, err := mcpclient.New(filepath.Join(cfg.ConfigDir, "mcp-servers.json"))
		if err != nil {
			_ = rt.Close()
			return nil, err
		}
		rt.mcpClients = manager
		go manager.Start()
	}

	// Establish conversation ownership before background memory consumers start.
	if initializeForeground != nil {
		if err := initializeForeground(rt); err != nil {
			_ = rt.Close()
			return nil, err
		}
	}
	rt.startMemoryWorker(logger)

	return rt, nil
}

// Storage returns the SD/eMMC storage manager, or nil when the runtime was
// built without one (NewRuntimeWithDeps).
func (r *Runtime) Storage() *StorageManager {
	return r.storage
}

func (r *Runtime) PhoneBridge() *PhoneBridge {
	return r.phoneBridge
}

// ttsProviderManager returns the process-wide provider manager shared by all
// TTS entrypoints. The stable manager exists even when TTS is not configured so
// a runtime provider switch is immediately visible to every consumer.
func (r *Runtime) ttsProviderManager() *tts.ProviderManager {
	if r == nil {
		return nil
	}
	r.ttsManagerOnce.Do(func() {
		if r.ttsManager != nil {
			return
		}
		manager, err := newTTSProviderManagerFromConfig(r.ConfigSnapshot(), r.logger)
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("TTS init failed: %v", err)
			} else {
				logging.Warnf("agent", "tts", "init failed, continuing without TTS: %v", err)
			}
		}
		if manager == nil {
			manager = tts.NewProviderManager(nil, &ttsLoggerAdapter{logger: r.logger})
		}
		r.ttsManager = manager
	})
	return r.ttsManager
}

func NewRuntimeWithDeps(cfg Config, models model.Model, memories *MemoryManager, tools *ToolSet, skillIndex *SkillIndex) *Runtime {
	rt := newRuntimeWithDeps(cfg, models, memories, tools, skillIndex)
	rt.startMemoryWorker(nil)
	return rt
}

// Construct shared services without starting consumers before foreground setup.
func newRuntimeWithDeps(cfg Config, models model.Model, memories *MemoryManager, tools *ToolSet, skillIndex *SkillIndex) *Runtime {
	waitForWakeupController := NewWaitForWakeupController()
	if tools != nil {
		if tool, ok := tools.Get(toolWaitForWakeup); ok {
			if waitTool, ok := tool.(*WaitForWakeupTool); ok && waitTool.controller != nil {
				waitForWakeupController = waitTool.controller
			}
		}
	}
	skillManager := NewSkillManager(skillIndex)
	if cfg.ConfigDir != "" {
		skillManager.SetUsagePath(filepath.Join(cfg.ConfigDir, "skill-state", "usage.json"))
	}

	var memoryDir string
	var longTermStore *LongTermMemoryStore
	if cfg.ConfigDir != "" {
		memoryDir = filepath.Join(cfg.ConfigDir, "memory")
		if memories != nil {
			// Use sync.Once to ensure exactly one goroutine creates the fallback store
			longTermStore = memories.EnsureLongTermStore(memoryDir)
		} else {
			// No manager provided, create a standalone store
			storeOpts := []LongTermMemoryOption{WithLifecycleDir(filepath.Join(memoryDir, "lifecycle"))}
			longTermStore = NewLongTermMemoryStore(filepath.Join(memoryDir, "long_term"), storeOpts...)
		}
		if tools != nil {
			tools.RegisterMemoryTools(cfg.ConfigDir, memoryDir, longTermStore)
		}
	}
	if tool, ok := tools.Get("save_memory"); ok && models != nil {
		if saveTool, ok := tool.(*SaveMemoryTool); ok {
			saveTool.SetRequestModel(models)
		}
	}
	if tool, ok := tools.Get("recall_memory"); ok && models != nil {
		if recallTool, ok := tool.(*RecallMemoryTool); ok {
			recallTool.SetRerankModel(models)
		}
	}

	rt := &Runtime{
		config:        cfg,
		models:        models,
		memories:      memories,
		tools:         tools,
		skills:        skillManager,
		waitForWakeup: waitForWakeupController,
		voiceNotifications: NewVoiceNotificationManager(
			cfg.VoiceNotifications,
			WithVoiceNotificationLocale(resolvedVoiceNotificationLocale(cfg)),
		),
		runtimeID:          uuid.NewString(),
		telemetrySessionID: uuid.NewString(),
		stateManager:       statemanager.NewStateManager(),
	}
	// Partition raw HTTP logs by the live conversation, which is the current
	// ContextManager session.
	if modelManager, ok := models.(*ModelManager); ok {
		modelManager.SetSessionIDProvider(func() string {
			if cfg.ConfigDir == "" {
				return ""
			}
			return contextmanager.CurrentSessionID(agentpath.ContextManagerSessionFolder(cfg.ConfigDir))
		})
	}
	if cfg.ConfigDir != "" {
		rt.installMemoryPlane(NewFilesystemMemoryPlane(memoryDir, LoadMemoryExtractionConfig(cfg.ConfigDir), nil, WithMemoryPlaneLongTermStore(longTermStore)))
		rt.markInterruptedEpisodesBestEffort()
	}
	rt.stateManager.RegisterUpdater(&deviceStateUpdater{snapshot: rt.ConfigSnapshot})
	rt.stateManager.RegisterUpdater(&sharedFilesStateUpdater{snapshot: rt.ConfigSnapshot})
	skillManager.SetDeviceTypeFunc(rt.deviceTypeFromState)
	rt.tools.SetRuntimeDeviceTypeFn(rt.deviceTypeFromState)
	rt.tools.SetDecisionConfigFn(rt.decisionConfig)
	rt.tools.SetUIGroundingFunc(rt.uiGroundingEnabled)
	if rt.tools != nil && cfg.UIGroundingEnabledOrDefault() {
		// Load the detector now so the first grounded screenshot does not wait
		// for it. Only the daemon's runtime has a tool set with real tools.
		setUIGroundingResident(true)
	}
	rt.sessionManager = newMemoryManagerSessionManager(memories)
	rt.initRunGate()
	return rt
}

func (r *Runtime) startMemoryWorker(runtimeLogger *Logger) {
	if r == nil {
		return
	}
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane == nil {
		r.episodeMemoryInitErr = nil
		return
	}
	if runtimeLogger != nil {
		plane.logger = runtimeLogger
	}
	plane.memoryWorkerMu.Lock()
	plane.tasks = r.TaskManager()
	plane.memoryWorkerMu.Unlock()
	err := plane.StartMemoryWorker(r.models)
	r.episodeMemoryInitErr = err
	if err == nil {
		r.startMemoryDocsWorker()
		return
	}
	if runtimeLogger != nil {
		runtimeLogger.Warn("[memory] worker disabled: %v", err)
		return
	}
	logging.Warnf("agent", "memory", "worker disabled: %v", err)
}

// EpisodeMemoryInitializationError reports why the background consolidation
// worker could not start. A nil error means it is running or not configured.
func (r *Runtime) EpisodeMemoryInitializationError() error {
	if r == nil {
		return nil
	}
	return r.episodeMemoryInitErr
}

func (r *Runtime) initRunGate() {
	if r == nil {
		return
	}
	r.runGateInit.Do(func() {
		r.runGate = make(chan struct{}, 1)
		r.runGate <- struct{}{}
	})
}

func (r *Runtime) decisionConfig() DecisionModelConfig {
	return r.ConfigSnapshot().Decision
}

func (r *Runtime) deviceTypeFromState() string {
	if r != nil && r.stateManager != nil {
		for _, entry := range r.stateManager.GetAllStates() {
			if entry.Key != "device_type" {
				continue
			}
			if deviceType, ok := normalizeDeviceType(entry.Value); ok {
				return deviceType
			}
		}
	}
	if r != nil {
		return r.ConfigSnapshot().DeviceTypeOrDefault()
	}
	return defaultDeviceType
}

func (r *Runtime) devicePlatformFromState() string {
	return deviceTypePlatform(r.deviceTypeFromState())
}

func (r *Runtime) devicePointerModeFromState() string {
	return DeviceConfig{DeviceType: r.deviceTypeFromState()}.PointerModeOrDefault()
}

func (r *Runtime) lockRun(ctx context.Context) (func(), error) {
	if r == nil {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.initRunGate()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.runGate:
		if err := ctx.Err(); err != nil {
			r.runGate <- struct{}{}
			return nil, err
		}
		return func() {
			r.runGate <- struct{}{}
		}, nil
	}
}

// Preempt terminates the currently active run and releases all associated
// resources (audio recording, TTS playback) via registered hooks.
func (r *Runtime) Preempt() {
	if r == nil {
		return
	}
	r.preemptMu.Lock()
	defer r.preemptMu.Unlock()
	if r.activeCancel != nil {
		r.activeCancel(errRunPreempted)
		r.lastPreemptTime = time.Now()
	}
	r.runPreemptHooksLocked()
}

func (r *Runtime) runPreemptHooksLocked() {
	for i, hook := range r.preemptHooks {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					if r.logger != nil {
						r.logger.Warn("[preempt] hook %d panicked: %v", i, recovered)
					} else {
						logging.Warnf("agent", "preempt", "hook %d panicked: %v", i, recovered)
					}
				}
			}()
			hook()
		}()
	}
}

// RegisterPreemptHook adds a callback invoked when a new run preempts the
// current one. Hooks should release interruptible playback (TTS); Classic
// continuous-mic sessions own recording separately and must not stop the mic here.
func (r *Runtime) RegisterPreemptHook(hook func()) {
	if r == nil || hook == nil {
		return
	}
	r.preemptMu.Lock()
	defer r.preemptMu.Unlock()
	r.preemptHooks = append(r.preemptHooks, hook)
}

// WasPreempted reports whether a preemption occurred within the last duration.
func (r *Runtime) WasPreempted(within time.Duration) bool {
	if r == nil {
		return false
	}
	r.preemptMu.Lock()
	defer r.preemptMu.Unlock()
	return !r.lastPreemptTime.IsZero() && time.Since(r.lastPreemptTime) < within
}

func (r *Runtime) NewEpisodeID() string {
	if r == nil || r.memoryPlane == nil {
		return ""
	}
	return newTaskEpisodeID(time.Now().UTC())
}

func (r *Runtime) MemoryPlane() MemoryPlane {
	if r == nil {
		return nil
	}
	return r.memoryPlane
}

func (r *Runtime) markInterruptedEpisodesBestEffort() {
	plane, ok := r.memoryPlane.(*FilesystemMemoryPlane)
	if !ok || plane == nil || plane.episodes == nil {
		return
	}
	episodes, err := plane.episodes.MarkRunningEpisodesInterruptedWithDetails(context.Background(), "agent restarted before the task episode completed")
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("[memory] mark interrupted episodes failed: %v", err)
		}
		return
	}
	if len(episodes) == 0 {
		return
	}
	r.exportInterruptedEpisodesBestEffort(episodes)
	if r.logger != nil {
		r.logger.Warn("[memory] marked %d running task episode(s) as interrupted", len(episodes))
	}
}

func (r *Runtime) exportInterruptedEpisodesBestEffort(episodes []TaskEpisode) {
	if len(episodes) == 0 {
		return
	}
	for _, episode := range episodes {
		r.enrichEpisodeRuntimeTelemetry(&episode, nil)
		if episode.Extra == nil {
			episode.Extra = map[string]interface{}{}
		}
		episode.Extra["interruption_source"] = "agent_restart"
		r.exportEpisodeBestEffort(episode, nil)
	}
}

func (r *Runtime) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Queued work runs as a Worker, never as a foreground request.
	if req.Worker != nil {
		taskID := req.StreamScope.TaskID
		if taskID == "" {
			taskID = "worker-" + uuid.NewString()
		}
		return r.RunWorker(ctx, taskID, req)
	}
	if r.userController != nil {
		return r.userController.Submit(ctx, req, req.WaitForIdle)
	}
	return r.runOwned(ctx, req)
}

func (r *Runtime) runOwned(ctx context.Context, req RunRequest) (result RunResult, runErr error) {

	defer func() {
		if runErr != nil && isLLMTurnFailureSource(runErr) {
			result.TurnFailure = TurnFailureFromError(runErr)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	if task := req.Worker; task != nil {
		req.Input = taskInput(req.Input, task.Material)
		req.Turn = NewTextTurnInput(req.Input, nil)
		req.MaxTokens = task.MaxTokens
	}
	if plane, ok := r.memoryPlane.(*FilesystemMemoryPlane); ok {
		plane.MemoryTaskStarted()
		defer plane.MemoryTaskFinished()
	}

	// Preempt any currently active run and its resources.
	if !req.WaitForIdle {
		r.Preempt()
	}

	unlockRun, err := r.lockRun(ctx)
	if err != nil {
		return RunResult{}, err
	}
	defer unlockRun()
	if r.userController != nil {
		req.StreamScope.ConversationID, req.StreamScope.SessionEpoch = r.UserAgentStreamIdentity()
	}
	r.configOperations.RLock()
	defer r.configOperations.RUnlock()

	// Register this run's cancel so future callers can preempt us.
	runCtx, runCancel := context.WithCancelCause(ctx)
	r.preemptMu.Lock()
	if r.pendingSessionClears > 0 {
		r.preemptMu.Unlock()
		runCancel(nil)
		return RunResult{}, context.Canceled
	}
	r.activeCancel = runCancel
	r.preemptMu.Unlock()
	defer func() {
		r.preemptMu.Lock()
		r.activeCancel = nil
		r.preemptMu.Unlock()
		runCancel(nil)
	}()

	// Check if we were preempted while waiting for runGate.
	if err := runCtx.Err(); err != nil {
		return RunResult{Preempted: true}, err
	}
	return r.withIOSKeyboardIsolationRun(runCtx, req.Worker, func(isolationCtx context.Context) (RunResult, error) {
		if req.OnRunActive != nil {
			req.OnRunActive(isolationCtx)
		}
		result, err := r.run(isolationCtx, req)
		if req.OnRunComplete != nil {
			req.OnRunComplete()
		}
		return result, err
	})
}

func (r *Runtime) withIOSKeyboardIsolationRun(
	ctx context.Context,
	worker *agenttask.Request,
	action func(context.Context) (RunResult, error),
) (result RunResult, runErr error) {
	tools := r.toolSnapshot()
	if tools == nil || tools.iosKeyboardIsolation == nil {
		return action(ctx)
	}
	controller := tools.iosKeyboardIsolation
	runErr = controller.withBatch(ctx, func(batchCtx context.Context) error {
		if worker != nil && worker.Kind == agenttask.KindGUI {
			batch := controller.batchFromContext(batchCtx)
			// Reserve exclusive HID access without re-enumerating USB up front.
			// Touch and pointer gestures already work on the detached iOS
			// touchpad profile; keyboard, text entry and Spotlight search tools
			// attach the USB keyboard on demand and detach once when the run ends.
			if err := batch.reserve(batchCtx); err != nil {
				return err
			}
		}
		result, runErr = action(batchCtx)
		return runErr
	})
	return result, runErr
}

func (r *Runtime) run(ctx context.Context, req RunRequest) (result RunResult, runErr error) {
	var err error

	startTime := time.Now()
	metrics := &RunMetrics{}
	turnInput := canonicalTurnInputFromRunRequest(req)
	preRunEvents := cloneTaskEpisodeEvents(turnInput.TelemetryEvents)
	normalizedInput := turnInput.InputText
	cfg := r.ConfigSnapshot()
	if r.waitForWakeup != nil {
		r.waitForWakeup.Consume()
	}

	if r.logger != nil {
		r.logger.Info("Starting agent run: input=%q modality=%s attachments=%d provider=%s model=%s", normalizedInput, turnInput.Modality, len(turnInput.Attachments), cfg.Model.Provider, cfg.Model.Model)
	}

	if normalizedInput == "" {
		return RunResult{}, errors.New("input is required")
	}

	runID := "run_" + uuid.NewString()
	episodeID := strings.TrimSpace(req.EpisodeID)
	if episodeID == "" && r.memoryPlane != nil {
		episodeID = newTaskEpisodeID(startTime.UTC())
	}
	var runEmitter *streamEventEmitter
	if req.StreamSink != nil {
		runEmitter = newStreamEventEmitter(req.StreamSink, req.StreamScope, req.RequestID, runID, episodeID)
		runEmitter.emit(context.Background(), stream.EventRunStarted, stream.VisibilityInternal,
			map[string]string{"episode_id": episodeID}, nil)
		defer func() {
			state := stream.TerminalCompleted
			if runErr != nil {
				state = stream.TerminalFailed
				if errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					state = stream.TerminalCancelled
				}
			}
			runEmitter.emit(context.Background(), stream.EventRunTerminal, stream.VisibilityInternal,
				map[string]string{"state": string(state), "error": streamErrorString(runErr)}, nil)
		}()
	}
	currentHints := r.currentEnvironmentHints()
	promptCapture := newTelemetryPromptCapture(r.ConfigSnapshot().Telemetry.EnabledOrDefault())
	var episodeRecorder *EpisodeRecorder
	var availableTools []langtools.Tool
	chunkRecalls := &atomic.Int64{}
	var output string
	episodeCommitted := false
	defer func() {
		if runErr == nil || episodeCommitted {
			return
		}
		metrics.TotalDuration = float64(time.Since(startTime).Milliseconds())
		if episodeRecorder == nil && r.memoryPlane != nil {
			retrieveReq := MemoryRetrieveRequest{
				Input:         normalizedInput,
				Attachments:   turnInput.Attachments,
				ToolNames:     toolNamesFromTools(availableTools),
				EpisodeID:     episodeID,
				TaskID:        req.StreamScope.TaskID,
				TaskCreatedAt: req.TaskCreatedAt,
				DeviceID:      defaultMemoryDeviceID,
				CurrentHints:  currentHints,
			}
			episodeRecorder = r.memoryPlane.NewEpisodeRecorder(retrieveReq, MemoryContext{})
			if episodeRecorder != nil {
				episodeRecorder.setStartedAtIfEarlier(episodeStartTimeWithEvents(startTime.UTC(), preRunEvents))
				episodeID = episodeRecorder.ID()
				startCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				if err := episodeRecorder.Start(startCtx); err != nil && r.logger != nil {
					r.logger.Warn("[memory] start failed episode trace failed: %v", err)
				}
				cancel()
				recordPreRunEpisodeEvents(episodeRecorder, preRunEvents)
			}
		}
		if episodeRecorder == nil {
			return
		}
		episodeID = episodeRecorder.ID()
		r.commitEpisodeBestEffort(episodeRecorder, nil, normalizedInput, output, metrics, runErr, promptCapture, chunkRecalls, req.AsyncEpisodeMaintenance)
		episodeCommitted = true
	}()

	if err := r.reloadSkillsIfDirty(); err != nil {
		return RunResult{}, err
	}

	contextWindow := r.effectiveContextWindow()
	if contextWindow > 0 {
		metrics.ContextWindow = contextWindow
		if r.logger != nil {
			r.logger.Info("Resolved model context window: context_window=%d", contextWindow)
		}
	}
	m := newTrackedModel(r.models, cfg.Model, metrics, promptCapture)

	sessionBeginStart := time.Now()
	beginResult, err := r.beginSession(ctx, SessionBeginRequest{
		AgentName:    "default",
		Input:        normalizedInput,
		Turn:         turnInput,
		RuntimeID:    r.runtimeID,
		EpisodeID:    episodeID,
		RequestID:    req.RequestID,
		RunID:        runID,
		CurrentHints: currentHints,
	})
	sessionBeginDuration := time.Since(sessionBeginStart).Milliseconds()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return RunResult{}, ctxErr
		}
		if r.logger != nil {
			r.logger.Warn("[memory] begin session failed; continuing without session update: %v", err)
		}
		beginResult = SessionBeginResult{}
	}
	if beginResult.PendingRecallCounter != nil {
		chunkRecalls = beginResult.PendingRecallCounter
	}
	sessionBeginEvent := TaskEpisodeEvent{
		Type:       runEventSessionBegin,
		Ts:         sessionBeginStart.Format(time.RFC3339Nano),
		DurationMs: &sessionBeginDuration,
	}

	availableTools, conactTools, err := r.runTools(req.Worker)
	if err != nil {
		return RunResult{}, err
	}
	availableTools = wrapSessionRecallTelemetry(availableTools, chunkRecalls)
	retrieveReq := MemoryRetrieveRequest{
		Input:         normalizedInput,
		Attachments:   turnInput.Attachments,
		ToolNames:     toolNamesFromTools(availableTools),
		EpisodeID:     episodeID,
		TaskID:        req.StreamScope.TaskID,
		TaskCreatedAt: req.TaskCreatedAt,
		DeviceID:      defaultMemoryDeviceID,
		CurrentHints:  currentHints,
	}
	// Memories are no longer retrieved up front. The agent pulls what it needs
	// on demand through the recall tools, which record the referenced IDs on the
	// episode recorder so Episode Memory consolidation checks those records first
	// for updates and conflicts.
	if r.memoryPlane != nil {
		episodeRecorder = r.memoryPlane.NewEpisodeRecorder(retrieveReq, MemoryContext{})
		if episodeRecorder != nil {
			episodeRecorder.setStartedAtIfEarlier(episodeStartTimeWithEvents(startTime.UTC(), preRunEvents))
			if err := episodeRecorder.Start(ctx); err != nil && r.logger != nil {
				r.logger.Warn("[memory] start episode failed: %v", err)
			}
			recordPreRunEpisodeEvents(episodeRecorder, preRunEvents)
			episodeRecorder.RecordEvent(sessionBeginEvent)
		}
	}
	if episodeRecorder != nil {
		episodeID = episodeRecorder.ID()
	}

	maxIterations := effectiveMaxIterations(cfg.MaxIterations)
	terminationCfg := cfg.TerminationPolicy
	if req.Worker != nil {
		maxIterations = effectiveWorkerMaxIterations(req.Worker.MaxIterations, cfg.MaxIterations)
		terminationCfg = effectiveWorkerTerminationPolicy(terminationCfg, req.Worker.Timeout)
	}

	// Record tool count in metrics for observability
	metrics.ToolCount = len(availableTools)

	callOptions := r.models.CallOptions()
	if req.MaxTokens > 0 {
		callOptions = append(callOptions, chains.WithMaxTokens(req.MaxTokens))
	}
	var streamCallbackHandler *runtimeCallbackHandler
	if req.StreamWriter != nil || req.EventHandler != nil || req.StreamSink != nil || req.SteerProvider != nil || r.logger != nil {
		streamCallbackHandler = &runtimeCallbackHandler{
			writer:       req.StreamWriter,
			metrics:      metrics,
			startTime:    startTime,
			logger:       r.logger,
			eventHandler: req.EventHandler,
			episodeID:    episodeID,
			runtimeID:    r.runtimeID,
			requestID:    req.RequestID,
			runID:        runID,
			episode:      episodeRecorder,
		}
		streamCallbackHandler.streamEmitter = runEmitter
	}
	if streamCallbackHandler != nil && (req.StreamWriter != nil || req.StreamSink != nil) {
		streamCallbackHandler.ResetStreaming(ctx)
		callOptions = append(callOptions, chains.WithStreamingFunc(func(ctx context.Context, chunk []byte) error {
			streamCallbackHandler.HandleStreamingFunc(ctx, chunk)
			return nil
		}))
	}
	var executorHandler callbacks.Handler
	if streamCallbackHandler != nil {
		executorHandler = streamCallbackHandler
	}
	// Read the user profile once per run: new sessions start with it and the
	// refresh below brings an existing session up to date. A worker that
	// already carries its system prompt skips the redundant disk read.
	var userProfile string
	var profileErr error
	var profile RoleProfile
	if req.Worker != nil {
		// A foreground-delegated GUI task uses the current Worker prompt.
		systemPrompt := strings.TrimSpace(req.Worker.SystemPrompt)
		if systemPrompt == "" {
			systemPrompt = r.WorkerSystemPrompt()
		}
		if req.onWorkerTurn != nil {
			systemPrompt += "\n\n" + workerReportInstructions(req.Worker.AllowCommentary)
			systemPrompt, availableTools = withFinishTool(ctx, systemPrompt, availableTools)
		}
		profile = RoleProfile{SystemPrompt: systemPrompt, Tools: availableTools, Worker: true}
	} else {
		userProfile, profileErr = r.runUserProfilePrompt(ctx, cfg, m)
		if profileErr != nil {
			r.memories.warnProfileReadFailure(profileErr)
		}
		profile = r.buildAgentProfile(r.skills, availableTools, userProfile)
	}
	var steerStatus steerConversationStatus
	var steerRecorder steerConversationRecorder
	if req.SteerProvider != nil {
		tracker := newSteerConversationTracker()
		steerStatus = tracker
		steerRecorder = tracker
	}

	cm, err := r.openExecutionConversation(ctx, req, cfg, profile.SystemPrompt, userProfile, profileErr)
	if err != nil {
		return RunResult{}, err
	}
	if episodeRecorder != nil {
		// Benchmark fixtures check original arguments even after a context fold.
		episodeRecorder.benchmarkToolEvidence = cfg.Benchmark.Token != ""
	}
	// A request to keep a secret may come a turn before the secret itself.
	episodeRecorder.setPriorUserTexts(recentUserTexts(cm, priorUserTurnsForMemoryRequests))
	// append runtime context as assistant message if present (e.g., voice interruption notification)
	if runtimeContext := strings.TrimSpace(req.RuntimeContext); runtimeContext != "" {
		if err := cm.AppendMessage(messages.Message{
			Role:    messages.MessageRoleAssistant,
			Content: runtimeContext,
		}); err != nil {
			return RunResult{}, err
		}
	}
	// append user message to context manager
	userMessage := userMessageFromInput(cm, turnInput.InputText, turnInput.Attachments)
	userMessage.Preplanned = req.Worker != nil && req.Worker.Kind == agenttask.KindGUI && req.Worker.FirstStep != nil
	if userMessage.Preplanned && req.Worker.FirstStep.Continue {
		// A launch followed by in-app work still needs the same memory recall
		// as an ordinary turn. Start it now and add it before the first model
		// turn, so the launch is not delayed by the decision model.
		turn := r.startTurnDecision(cm, turnInput.InputText)
		req.deferredRecall = func() string { return recalledMemoriesText(turn().Recalled) }
	}
	var turn []messages.Message
	var settleNotice func()
	if req.Worker == nil && r.userController != nil {
		if notice, settle := ForegroundContext(r.WorkerTasks()); notice != "" {
			turn = append(turn, messages.Message{Role: messages.MessageRoleNotice, Content: notice})
			settleNotice = settle
		}
	}
	appended, err := cm.AppendMessagesWithResult(append(turn, userMessage))
	if err != nil {
		return RunResult{}, err
	}
	if settleNotice != nil {
		settleNotice()
	}
	if streamCallbackHandler != nil && streamCallbackHandler.streamEmitter != nil {
		contextRole := "backend"
		if cfg.UsesLiveSession() {
			contextRole = "user"
		}
		emitAppendedStateEvents(
			ctx,
			appended,
			streamCallbackHandler.streamEmitter,
			episodeID,
			contextRole,
		)
	}

	notices, err := startRunNotices(func() *contextmanager.ContextManager { return cm }, runID)
	if err != nil {
		return RunResult{}, err
	}
	// Covers preparation failures before AgentLoop starts as well as panics.
	defer notices.finishOnReturn(ctx, &runErr)

	contextCompactor := newRunCompactor(cfg, r.models, m, metrics, promptCapture)
	budgetContextWindow := contextWindow
	if budgetContextWindow <= 0 {
		budgetContextWindow = r.models.Spec().ContextWindow
	}
	maxResponseTokens := defaultOutputReservation(r.models.Spec())
	if cfg.Model.MaxResponseTokens > 0 {
		maxResponseTokens = cfg.Model.MaxResponseTokens
	}
	if req.MaxTokens > 0 {
		maxResponseTokens = req.MaxTokens
	}
	usableInputBudget := toolResultUsableInputBudget(budgetContextWindow, maxResponseTokens)
	contextBudgetOptions := chains.GetLLMCallOptions(callOptions...)
	contextBudgetOptions = append(contextBudgetOptions, llms.WithTools((&FunctionAgent{Tools: profile.Tools}).toolsAsLLM()))
	contextBudget := newRunContextBudget(r, cfg, contextCompactor, episodeRecorder, usableInputBudget, contextWindow)
	if err := contextBudget.prepare(ctx, cm, contextBudgetOptions); err != nil {
		return RunResult{}, err
	}

	conactEnabled := cfg.supportsConact() && r.executionKind != agenttask.KindBackground

	agentLoop := AgentLoop{Model: m, Profile: profile, MaxIterations: maxIterations, CallbacksHandler: executorHandler, Recorder: episodeRecorder, contextManager: cm}
	if req.Worker != nil && req.Worker.Kind == agenttask.KindGUI && req.Worker.FirstStep != nil && !req.Worker.FirstStep.Continue {
		agentLoop.VerifyModel = newTrackedFastHelperModel(r.models, metrics, promptCapture)
	}
	agentLoop.notices = notices
	agentLoop.ScreenState = r.screenState
	agentLoop.SteerRecorder = steerRecorder
	agentLoop.ToolResultObserver = newScreenToolResultObserver(r.screenState)
	agentLoop.TerminationPolicy = NewTerminationPolicy(terminationCfg)
	agentLoop.DevicePlatform = r.devicePlatformFromState()
	agentLoop.PointerMode = r.devicePointerModeFromState()
	agentLoop.ContextBudgetGuard = contextBudget.guard
	if contextBudget.thresholdCompactionEnabled() {
		agentLoop.ContextCompactionTrigger = contextBudget.compactionTrigger
		agentLoop.ContextThresholdCompaction = contextBudget.compactAtThreshold
	}
	agentLoop.ContextOverflowRecovery = contextBudget.recoverOverflow

	loopCtx := context.WithValue(ctx, deviceCLIRuntimeKey{}, r)
	if req.Worker == nil {
		loopCtx = WithRecallBoundary(loopCtx, req.RequestID, startTime, req.StreamScope)
	}
	if r.userController != nil && req.Worker == nil {
		lease := &classicDeviceLease{permission: &r.devicePermission}
		r.activeClassicLease = lease
		defer func() {
			lease.release()
			r.activeClassicLease = nil
		}()
		loopCtx = context.WithValue(loopCtx, classicDeviceLeaseKey{}, lease)
	}
	if req.LiveActivityEventHandler != nil {
		loopCtx = context.WithValue(loopCtx, deviceCLIActivityKey{}, req.LiveActivityEventHandler)
	}
	if conactEnabled {
		agentLoop.conact = newConactRun(r)
		agentLoop.conact.beginInput(appended.Messages)
		agentLoop.conactToolNames = conactTools
	}
	var completed bool
	output, completed, err = req.runAgentSession(loopCtx, agentLoop, m.inner, normalizedInput, callOptions...)
	// If the agent couldn't parse the LLM output format, extract the raw
	// text and return it as the response instead of failing.
	if errors.Is(err, agents.ErrUnableToParseOutput) {
		raw := err.Error()
		const prefix = "unable to parse agent output: "
		if idx := strings.Index(raw, prefix); idx >= 0 {
			output = strings.TrimSpace(raw[idx+len(prefix):])
			err = nil
			completed = true
		}
	}
	// A worker stopped by a loop guard before its final answer did not finish
	// the task, the same as an in-memory worker.
	if req.Worker != nil && err == nil && !completed {
		err = fmt.Errorf("%w: %s", errWorkerIncomplete, output)
	}
	// End execution tracking before session bookkeeping and TTS. Canceling
	// playback after a completed loop must not mark its task interrupted.
	if noticeErr := notices.finish(ctx, err); noticeErr != nil {
		err = errors.Join(err, noticeErr)
	}
	if err != nil {
		return RunResult{}, err
	}

	output = strings.TrimSpace(output)
	metrics.TotalDuration = float64(time.Since(startTime).Milliseconds())
	if r.logger != nil && metrics.PromptTokens > 0 {
		r.logger.Info("LLM usage: prompt_tokens=%d completion_tokens=%d total_tokens=%d cached_tokens=%d cache_hit_rate=%.1f%%",
			metrics.PromptTokens, metrics.CompletionTokens, metrics.TotalTokens,
			metrics.CachedPromptTokens, metrics.CacheHitRate()*100)
	}
	commitReq := SessionCommitRequest{
		AgentName: "default",
		Input:     normalizedInput,
		Output:    output,
		Metrics:   metrics,
		RuntimeID: r.runtimeID,
		EpisodeID: episodeID,
		RequestID: req.RequestID,
		RunID:     runID,
	}
	if steerStatus != nil && steerStatus.HasSteerMessages() {
		commitReq.Steers = steerStatus.SteerMessages()
	}

	_, err = r.commitSession(ctx, commitReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return RunResult{}, ctxErr
		}
		if r.logger != nil {
			r.logger.Warn("[memory] commit session failed; returning model output anyway: %v", err)
		}
	}
	if streamCallbackHandler != nil {
		streamCallbackHandler.HandleAssistantOutput(ctx, output)
	}
	r.commitEpisodeBestEffort(episodeRecorder, nil, normalizedInput, output, metrics, nil, promptCapture, chunkRecalls, req.AsyncEpisodeMaintenance)
	episodeCommitted = true

	waitForWakeupRequested, waitForWakeupReason := false, ""
	if r.waitForWakeup != nil {
		waitForWakeupRequested, waitForWakeupReason = r.waitForWakeup.Consume()
	}
	return RunResult{
		Output:                 output,
		EpisodeID:              episodeID,
		Metrics:                metrics,
		WaitForWakeupRequested: waitForWakeupRequested,
		WaitForWakeupReason:    waitForWakeupReason,
		SleepRequested:         waitForWakeupRequested,
		SleepReason:            waitForWakeupReason,
	}, nil
}

// UserProfilePrompt returns the saved profile, preference, and rule memories
// in the format the backend system prompt carries. It returns "" with a nil
// error only when the user has none; a read failure is an error, so callers
// keep the profile they already have.
func (r *Runtime) UserProfilePrompt(ctx context.Context) (string, error) {
	if r == nil {
		return "", nil
	}
	userProfile, err := r.storedUserProfilePrompt(ctx)
	if err != nil {
		r.memories.warnProfileReadFailure(err)
	}
	return userProfile, err
}

// StoredUserContextProfile returns the user profile section the saved
// realtime user context carries, or "" when it has none.
func (r *Runtime) StoredUserContextProfile() string {
	systemPrompt, ok, err := r.currentUserContextSystemPrompt()
	if err != nil || !ok {
		return ""
	}
	return userProfileSection(systemPrompt)
}

func (r *Runtime) getSystemPrompt() string {
	userProfile, err := r.storedUserProfilePrompt(context.Background())
	if err != nil {
		r.memories.warnProfileReadFailure(err)
	}
	return r.buildAgentProfile(r.skills, r.availableTools(), userProfile).SystemPrompt
}

// sessionChunkWriter builds the writer that persists a compacted conversation
// span as a searchable chunk. Compaction, overflow recovery, and fresh task
// conversations share this construction.
func (r *Runtime) sessionChunkWriter() *SessionChunkWriter {
	if r == nil {
		return nil
	}
	configDir := r.ConfigSnapshot().ConfigDir
	if configDir == "" {
		return nil
	}
	extraction := DefaultMemoryExtractionConfig()
	if r.memories != nil {
		extraction = r.memories.extraction
	}
	return NewSessionChunkWriter(r.executionSessionFolder(), extraction)
}

func hasPriorUserMessage(manager *contextmanager.ContextManager) bool {
	if manager == nil {
		return false
	}
	for _, message := range manager.CloneMessageList() {
		if message.Role == messages.MessageRoleUser {
			return true
		}
	}
	return false
}

// stateHookFor picks the state hook for a conversation of this Runtime: a
// Worker execution session gets the worker hook, any other the foreground one.
func (r *Runtime) stateHookFor(manager *contextmanager.ContextManager) contextmanager.AppendMessageHook {
	// A persisted background schedule gets the same device-free input as
	// an in-memory background Worker, never a GUI state or screenshot.
	if r.executionKind == agenttask.KindBackground {
		return nil
	}
	if r.executionFolder != "" {
		return r.workerStateHook(manager)
	}
	return r.foregroundStateHook(manager)
}

// foregroundStateHook builds the state message for a user turn in the shared
// backend conversation, including memory document changes since that
// conversation's system message was written.
func (r *Runtime) foregroundStateHook(manager *contextmanager.ContextManager) contextmanager.AppendMessageHook {
	return r.stateHook(manager, true)
}

// workerStateHook builds the state message for a user turn in a worker's own
// conversation. Memory document changes stay pending for the foreground.
func (r *Runtime) workerStateHook(manager *contextmanager.ContextManager) contextmanager.AppendMessageHook {
	return r.stateHook(manager, false)
}

// stateHook reads and stores only through manager, the conversation the hook
// is attached to.
func (r *Runtime) stateHook(manager *contextmanager.ContextManager, memoryDocsUpdates bool) contextmanager.AppendMessageHook {
	return func(message messages.Message) contextmanager.AppendMessageHookResult {
		if message.Role != messages.MessageRoleUser {
			return contextmanager.AppendMessageHookResult{Message: &message}
		}
		if r.userController != nil {
			if mode, _ := r.userController.Snapshot(); mode != useragent.Classic {
				return contextmanager.AppendMessageHookResult{Message: &message}
			}
		}
		// The decision model reads the utterance while the screenshot is
		// captured, so it only adds latency when it is the slower of the two.
		// A turn with the user's own image takes no screenshot but still gets
		// the memory recall from the same request.
		var attachment *messages.Attachment
		var grounding *screenshotGrounding
		var recalled string
		// A preplanned input has its own freshness check and post-action
		// observation. Do not run a second grounding pass before dispatch.
		if !message.Preplanned {
			turn := r.startTurnDecision(manager, message.Content)
			if !messageHasImageAttachment(message) {
				attachment, grounding = r.captureStateScreenshot(manager, func() bool {
					return !turn().SkipScreenshot
				})
			}
			recalled = recalledMemoriesText(turn().Recalled)
		}
		message.Preplanned = false
		entries := r.stateManager.GetAllStates()
		// format state entries into a list
		// example:
		// key1: value1
		// key2: value2
		// ...
		var formated strings.Builder
		for _, entry := range entries {
			if strings.TrimSpace(entry.Value) == "" {
				continue
			}
			fmt.Fprintf(&formated, "%s: %s\n", entry.Key, entry.Value)
		}
		if caption := screenshotGroundingCaption(grounding, deviceCLIGroundingCoordinates); caption != "" {
			formated.WriteString(caption + "\n")
		}
		formated.WriteString(recalled)
		if memoryDocsUpdates {
			formated.WriteString(r.takeMemoryDocsUpdate())
		}
		firstTurn := !hasPriorUserMessage(manager)
		if firstTurn && !memoryDocsUpdates {
			// A worker's system prompt has no profile section, so the profile
			// current when its conversation starts arrives here.
			if profile := r.workerUserProfile(); profile != "" {
				if formated.Len() != 0 {
					formated.WriteByte('\n')
				}
				formated.WriteString(profile)
			}
		}
		if firstTurn {
			if hint := r.conactLandmarkHint(); hint != "" {
				if formated.Len() != 0 {
					formated.WriteByte('\n')
				}
				formated.WriteString(hint)
			}
		}
		if formated.Len() == 0 && attachment == nil {
			return contextmanager.AppendMessageHookResult{
				Message: &message,
			}
		}
		// create a new StateMessage
		stateMessage := messages.Message{
			Role:    messages.MessageRoleState,
			Content: formated.String(),
		}
		if attachment != nil {
			stateMessage.Attachments = []messages.Attachment{*attachment}
		}
		return contextmanager.AppendMessageHookResult{
			Before:  []messages.Message{stateMessage},
			Message: &message,
			After:   []messages.Message{},
		}
	}
}

// workerUserProfile is the user profile section for a worker's first turn, or
// "" when the user has none or it cannot be read.
func (r *Runtime) workerUserProfile() string {
	profile, err := r.storedUserProfilePrompt(context.Background())
	if err != nil {
		r.memories.warnProfileReadFailure(err)
		return ""
	}
	if profile = strings.TrimSpace(profile); profile == "" {
		return ""
	}
	return strings.TrimSpace(currentUserProfileSectionHeader()) + "\n" + profile + "\n"
}

// emitAppendedStateEvents publishes hook-inserted state after the append commits.
func emitAppendedStateEvents(
	ctx context.Context,
	appended contextmanager.AppendResult,
	emitter *streamEventEmitter,
	episodeID string,
	contextRole string,
) {
	if emitter == nil {
		return
	}
	for i, item := range appended.Messages {
		if item.Role != messages.MessageRoleState {
			continue
		}
		message, ok := webMessageFromContextMessage(item, contextRole)
		if !ok {
			continue
		}
		message.RequestID = fmt.Sprintf("context-%s-%d", contextRole, appended.Start+i)
		message.EpisodeID = episodeID
		emitter.emit(ctx, stream.EventStateUpdated, stream.VisibilityUser, message, nil)
	}
}

func messageHasImageAttachment(message messages.Message) bool {
	for _, attachment := range message.Attachments {
		if isImageMIMEType(attachment.MIMEType) {
			return true
		}
	}
	return false
}

// uiGroundingEnabled reads the live ui_grounding_enabled setting.
func (r *Runtime) uiGroundingEnabled() bool {
	return r.ConfigSnapshot().UIGroundingEnabledOrDefault()
}

// A steer runs between tool calls and can reuse the current Classic lease.
// Before the first device command, borrow permission only for the capture.
// GUI Workers already own their device for the execution segment.
func (r *Runtime) readStateScreenshot(ctx context.Context, tool langtools.Tool, ground bool) (string, error) {
	if r.userController != nil && !r.activeClassicLease.held() {
		release, _, _ := r.devicePermission.tryAcquire("")
		if release == nil {
			return "", fmt.Errorf("device busy")
		}
		defer release()
	}
	return readDeviceScreenshot(ctx, tool, ground)
}

func readDeviceScreenshot(ctx context.Context, tool langtools.Tool, ground bool) (string, error) {
	if fastTool, ok := tool.(interface {
		CallWithoutStartupWait(context.Context, bool) (string, error)
	}); ok {
		return fastTool.CallWithoutStartupWait(ctx, ground)
	}
	return tool.Call(ctx, "{}")
}

// captureStateScreenshot captures the screenshot attached to a user turn and,
// when UI Grounding is on, its grounding result for the state message text.
//
// keep, when set, is asked after the capture and before the screenshot is
// stored; returning false discards it.
func (r *Runtime) captureStateScreenshot(manager *contextmanager.ContextManager, keep func() bool) (*messages.Attachment, *screenshotGrounding) {
	tools := r.toolSnapshot()
	if r == nil || tools == nil || manager == nil {
		return nil, nil
	}
	screenshotTool, ok := tools.Get("screenshot")
	if !ok || screenshotTool == nil {
		return nil, nil
	}

	r.waitReference.Store(nil)
	var sample progressSample
	output, err := r.readStateScreenshot(withProgressSample(context.Background(), &sample, nil), screenshotTool, tools.UIGroundingEnabled())
	if err != nil {
		if r.logger != nil {
			r.logger.Debug("[state] screenshot unavailable: %v", err)
		}
		return nil, nil
	}
	observation, ok := parseScreenshotObservation(output)
	observation = compressCLIFrame(observation)
	if !ok {
		if r.logger != nil {
			r.logger.Debug("[state] screenshot output is not a valid visual observation")
		}
		return nil, nil
	}
	if keep != nil && !keep() {
		return nil, nil
	}
	attachment, err := manager.StoreAttachment(observation.MIMEType, observation.ImageBytes)
	if err != nil {
		if r.logger != nil {
			r.logger.Debug("[state] failed to store screenshot attachment: %v", err)
		}
		return nil, nil
	}
	attachment.Source = messages.AttachmentSourceScreenshotObservation
	r.rememberWaitReference(tools, sample, sample.plain)
	return &attachment, observation.Result.Grounding
}

func (r *Runtime) beginSession(ctx context.Context, req SessionBeginRequest) (SessionBeginResult, error) {
	if r == nil || r.sessionManager == nil {
		return SessionBeginResult{}, nil
	}
	return r.sessionManager.BeginRun(ctx, req)
}

func (r *Runtime) commitSession(ctx context.Context, req SessionCommitRequest) (SessionCommitResult, error) {
	if r == nil || r.sessionManager == nil {
		return SessionCommitResult{}, nil
	}
	return r.sessionManager.CommitRun(ctx, req)
}

func (r *Runtime) currentEnvironmentHints() CurrentEnvironmentHints {
	if r.toolSnapshot() != nil {
		return r.toolSnapshot().CurrentEnvironmentHints(currentEnvironmentHintMaxAge)
	}
	return CurrentEnvironmentHints{}
}

func (r *Runtime) effectiveContextWindow() int {
	if r == nil {
		return 0
	}
	return r.contextWindowForModel(r.models)
}

func (r *Runtime) contextWindowForModel(m model.Model) int {
	if m != nil {
		if spec := m.Spec(); spec.ContextWindow > 0 {
			return spec.ContextWindow
		}
	}
	if r.memories != nil {
		return r.memories.effectiveContextWindow()
	}
	return 0
}

// lockForSessionClear stops the active run and waits for it to finish writing
// before allowing session rotation. A run that acquires the gate while a clear
// is pending must exit without starting work on the old session.
func (r *Runtime) lockForSessionClear(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.preemptMu.Lock()
	r.pendingSessionClears++
	if r.activeCancel != nil {
		r.activeCancel(context.Canceled)
	}
	r.runPreemptHooksLocked()
	resetUserContext := r.userContextResetHook
	r.preemptMu.Unlock()

	releaseClear := func() {
		r.preemptMu.Lock()
		r.pendingSessionClears--
		r.preemptMu.Unlock()
	}
	if resetUserContext != nil {
		if err := resetUserContext(ctx); err != nil {
			releaseClear()
			return nil, err
		}
	}
	unlock, err := r.lockRun(ctx)
	if err != nil {
		releaseClear()
		return nil, err
	}
	return func() {
		releaseClear()
		unlock()
	}, nil
}

func (r *Runtime) ClearMemory(ctx context.Context) error {
	unlock, err := r.lockForSessionClear(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	userSystemPrompt, hasUserContext, err := r.currentUserContextSystemPrompt()
	if err != nil {
		return err
	}
	// Clearing deletes the conversations the memory worker reads, so their
	// unconsolidated turns are kept for consolidation first.
	if err := r.prepareMemoryDocsForClear(); err != nil {
		return fmt.Errorf("keep unconsolidated memory messages before clear: %w", err)
	}
	if err := clearUserImportFiles(r.ConfigSnapshot().ConfigDir); err != nil {
		return err
	}
	if err := r.clearWorkerConversations(); err != nil {
		return err
	}
	if err := contextmanager.ClearAllSessions(agentpath.ContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)); err != nil {
		return fmt.Errorf("clear backend context sessions: %w", err)
	}
	if err := contextmanager.ClearAllSessions(agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)); err != nil {
		return fmt.Errorf("clear user context sessions: %w", err)
	}
	if err := r.clearProactiveFeed(); err != nil {
		return err
	}
	if err := r.rotateContext(); err != nil {
		return fmt.Errorf("create backend context session: %w", err)
	}
	if r.userController != nil {
		if err := r.loadUserConversationID(true); err != nil {
			return err
		}
		r.NextUserAgentEngineEpoch()
	} else if hasUserContext {
		if err := r.rotateUserContext(userSystemPrompt); err != nil {
			return err
		}
	}
	return nil
}

// RegisterUserContextResetHook installs the active realtime-session reset
// callback. The hook stops the session and waits for its final context writes
// before clearing history, or returns an error if the clear request expires.
func (r *Runtime) RegisterUserContextResetHook(hook func(context.Context) error) (func(), error) {
	r.preemptMu.Lock()
	defer r.preemptMu.Unlock()
	if r.pendingSessionClears > 0 {
		return nil, context.Canceled
	}
	r.userContextResetGen++
	generation := r.userContextResetGen
	r.userContextResetHook = hook
	return func() {
		r.preemptMu.Lock()
		defer r.preemptMu.Unlock()
		if r.userContextResetGen == generation {
			r.userContextResetHook = nil
		}
	}, nil
}

func (r *Runtime) currentUserContextSystemPrompt() (string, bool, error) {
	if r == nil || strings.TrimSpace(r.ConfigSnapshot().ConfigDir) == "" {
		return "", false, nil
	}
	folder := agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
	currentSessionPath := filepath.Join(folder, ".current_session")
	if _, err := os.Stat(currentSessionPath); err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat current user context session: %w", err)
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil {
		return "", false, fmt.Errorf("load current user context session: %w", err)
	}
	for _, message := range manager.MessageListDump().Messages {
		if message.Role == messages.MessageRoleSystem {
			return message.Content, true, nil
		}
	}
	return "", false, fmt.Errorf("current user context session has no system prompt")
}

func (r *Runtime) rotateUserContext(systemPrompt string) error {
	if r == nil || strings.TrimSpace(r.ConfigSnapshot().ConfigDir) == "" {
		return nil
	}
	folder := agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
	if _, err := contextmanager.NewContextManager(folder, systemPrompt); err != nil {
		return fmt.Errorf("create user context session: %w", err)
	}
	return recordConversationIdentity(folder, userConversationIdentity(r.ConfigSnapshot()))
}

func (r *Runtime) MarkSkillsDirty() {
	r.skillsReloadMu.Lock()
	defer r.skillsReloadMu.Unlock()
	r.skillsDirty = true
}

func (r *Runtime) lookupSkill(dir, name string) (*SkillDefinition, error) {
	cfg := r.ConfigSnapshot()
	if len(cfg.SkillsDirs) == 1 && cfg.SkillsDirs[0] == dir {
		if err := r.reloadSkillsIfDirty(); err != nil {
			return nil, err
		}
		if skill, ok := r.skills.GetIndex().Get(name); ok && fileExists(skill.FilePath) {
			return skill, nil
		}
	}
	// External writes and moves do not mark the prompt index dirty.
	return lookupSkillOnDisk(dir, name)
}

func (r *Runtime) reloadSkillsIfDirty() error {
	r.skillsReloadMu.Lock()
	defer r.skillsReloadMu.Unlock()

	if !r.skillsDirty {
		return nil
	}
	if len(r.ConfigSnapshot().SkillsDirs) == 0 {
		r.skillsDirty = false
		return nil
	}

	index, err := LoadSkillsFromDirs(r.ConfigSnapshot().SkillsDirs)
	if err != nil {
		return fmt.Errorf("reload skills: %w", err)
	}
	r.skills.ReplaceIndex(index)
	r.skillsDirty = false
	return nil
}

func (r *Runtime) ClearAllMemory(ctx context.Context) error {
	// Cancel idle extraction before waiting for in-flight batches to drain.
	r.MemoryTaskStarted()
	defer r.MemoryTaskFinished()

	unlock, err := r.lockForSessionClear(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	// Clear session transcripts before ClearAll acquires the memory
	// consolidation lock, so any consolidation queued behind ClearAll cannot
	// re-read old session messages after the cursor state is deleted.
	if err := clearUserImportFiles(r.ConfigSnapshot().ConfigDir); err != nil {
		return err
	}
	if err := r.clearWorkerConversations(); err != nil {
		return err
	}
	if err := contextmanager.ClearAllSessions(agentpath.ContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)); err != nil {
		return fmt.Errorf("clear backend context sessions: %w", err)
	}
	if err := contextmanager.ClearAllSessions(agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)); err != nil {
		return fmt.Errorf("clear user context sessions: %w", err)
	}
	// The feed is cleared after the memory it is derived from, and even when
	// that removal fails. An evaluation that read the memory before is
	// discarded, and one that starts afterwards finds none.
	if err := errors.Join(r.memories.ClearAll(ctx, "default"), r.clearProactiveFeed()); err != nil {
		return err
	}
	if err := r.rotateContext(); err != nil {
		return fmt.Errorf("create backend context session: %w", err)
	}
	if r.userController != nil {
		if err := r.loadUserConversationID(true); err != nil {
			return err
		}
		r.NextUserAgentEngineEpoch()
	}

	return nil
}

func (r *Runtime) ContextDump() contextmanager.MessageListDump {
	if r == nil {
		return contextmanager.MessageListDump{}
	}
	if r.contextManager != nil {
		return r.contextManager.MessageListDump()
	}
	if strings.TrimSpace(r.ConfigSnapshot().ConfigDir) == "" {
		return contextmanager.MessageListDump{}
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(r.executionSessionFolder())
	if err != nil || manager == nil {
		return contextmanager.MessageListDump{}
	}
	return manager.MessageListDump()
}

// UserContextDump returns the persisted realtime foreground context.
func (r *Runtime) UserContextDump() contextmanager.MessageListDump {
	if r == nil {
		return contextmanager.MessageListDump{}
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir))
	if err != nil || manager == nil {
		return contextmanager.MessageListDump{}
	}
	return manager.MessageListDump()
}

// WebContextDump returns the context that the Web UI should display for the
// active input mode.
func (r *Runtime) WebContextDump() contextmanager.MessageListDump {
	if r == nil {
		return contextmanager.MessageListDump{}
	}
	if r.userController != nil || r.ConfigSnapshot().UsesLiveSession() {
		return r.UserContextDump()
	}
	return r.ContextDump()
}

// WebContextWindow returns one range of the context that WebContextDump
// would return, copying only that range.
func (r *Runtime) WebContextWindow(selectRange func(sessionID string, view []messages.Message) (start, end int)) contextmanager.MessageListWindow {
	if r == nil {
		return contextmanager.MessageListWindow{}
	}
	cfg := r.ConfigSnapshot()
	realtime := r.userController != nil || cfg.UsesLiveSession()
	if !realtime && r.contextManager != nil {
		return r.contextManager.MessageListWindow(selectRange)
	}
	folder := agentpath.UserContextManagerSessionFolder(cfg.ConfigDir)
	if !realtime {
		if strings.TrimSpace(cfg.ConfigDir) == "" {
			return contextmanager.MessageListWindow{}
		}
		folder = agentpath.ContextManagerSessionFolder(cfg.ConfigDir)
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil || manager == nil {
		return contextmanager.MessageListWindow{}
	}
	return manager.MessageListWindow(selectRange)
}

// ReadContextAttachment reads an attachment registered in the user or backend
// context. It never accepts an arbitrary filesystem path.
func (r *Runtime) ReadContextAttachment(role, attachmentID string) ([]byte, string, error) {
	if r == nil {
		return nil, "", fmt.Errorf("runtime is unavailable")
	}
	var folder string
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		folder = agentpath.UserContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
	case "backend":
		folder = agentpath.ContextManagerSessionFolder(r.ConfigSnapshot().ConfigDir)
	default:
		return nil, "", fmt.Errorf("invalid context role")
	}
	manager, err := contextmanager.LoadContextManagerFromCurrentSession(folder)
	if err != nil {
		return nil, "", err
	}
	mimeType := "application/octet-stream"
	for _, message := range manager.MessageListDump().Messages {
		for _, attachment := range message.Attachments {
			if filepath.Base(attachment.FilePath) == filepath.Base(attachmentID) {
				mimeType = attachment.MIMEType
				break
			}
		}
	}
	data, err := manager.ReadAttachment(attachmentID)
	if err != nil {
		return nil, "", err
	}
	return data, mimeType, nil
}

// initializeContextManager loads the backend conversation, starting a new one
// when the model changed since it was recorded, for example while the Agent
// was stopped. A live model change rotates at the next task boundary instead.
func (r *Runtime) initializeContextManager(cfg Config, systemPrompt string) (*contextmanager.ContextManager, error) {
	folder := r.executionSessionFolder()
	if r.userController != nil {
		if err := portableUserContext(folder); err != nil {
			return nil, err
		}
	}
	if err := startConversationForIdentity(folder, r.conversationIdentity(), systemPrompt); err != nil {
		return nil, err
	}
	manager, err := InitializeContextManager(systemPrompt, folder, nil)
	if err != nil {
		return nil, err
	}
	manager.AddAppendMessageHook(r.stateHookFor(manager))
	return manager, nil
}

func (r *Runtime) rotateContext() error {
	var err error
	if r.contextManager == nil {
		r.contextManager, err = r.initializeContextManager(r.ConfigSnapshot(), r.getSystemPrompt())
		if err != nil {
			return err
		}
		return nil
	}
	candidate, err := contextmanager.NewContextManagerCandidate(r.executionSessionFolder(), r.getSystemPrompt())
	if err != nil {
		return err
	}
	return r.contextManager.Activate(candidate)
}

func (r *Runtime) availableTools() []langtools.Tool {
	if r == nil || r.toolSnapshot() == nil {
		return nil
	}
	cfg := r.ConfigSnapshot()
	tools := NewToolSpecs(r.toolSnapshot().All()).AgentToolsForPlatform(r.devicePlatformFromState())
	filtered := tools[:0]
	for _, tool := range tools {
		// Keep the underlying Bridge handlers registered for CLI dispatch,
		// but give the model only one entry point for these operations.
		switch tool.Name() {
		case toolBridgeClipboard, toolBridgeCalendar, toolBridgeContacts, toolBridgeLocation, toolBridgeHealth:
			continue
		}
		if !builtInToolSpecMetadata[tool.Name()].UIOperation {
			if shell, ok := tool.(*ShellTool); ok {
				copy := *shell
				copy.deviceCLI = !cfg.headlessBenchmark()
				tool = &copy
			}
			filtered = append(filtered, tool)
		}
	}
	tools = filtered
	if r.mcpClients != nil {
		for _, tool := range r.mcpClients.Tools() {
			tools = append(tools, tool)
		}
	}
	return benchmarkHeadlessTools(cfg, benchmarkMockTools(cfg, r.filterPhoneBridgeAgentTools(tools)))
}

// AvailableTools returns the runtime-filtered tools exposed to the
// conversational agent for the current device platform and bridge state.
func (r *Runtime) AvailableTools() []langtools.Tool {
	return r.availableTools()
}

// installMemoryPlane keeps memoryPlane a true nil interface when no memory
// directory is configured, so nil checks on the interface hold.
func (r *Runtime) installMemoryPlane(plane *FilesystemMemoryPlane) {
	if plane == nil {
		r.memoryPlane = nil
		return
	}
	r.memoryPlane = plane
}

// WorkerSystemPrompt is the system prompt of a GUI worker. It depends
// only on configuration, skills and tools, so GUI tasks share a cacheable
// prefix. The user profile reaches the worker in its first state message.
func (r *Runtime) WorkerSystemPrompt() string {
	if r == nil {
		return ""
	}
	return r.buildExecutionProfile(r.skills, r.availableTools(), "", true).SystemPrompt
}

// MemoryTaskStarted pauses idle memory maintenance while a foreground
// interaction (such as a live realtime voice session) is active.
func (r *Runtime) MemoryTaskStarted() {
	if r == nil {
		return
	}
	if plane, ok := r.memoryPlane.(*FilesystemMemoryPlane); ok && plane != nil {
		plane.MemoryTaskStarted()
	}
}

// MemoryTaskFinished resumes the idle memory maintenance window once a
// foreground interaction ends.
func (r *Runtime) MemoryTaskFinished() {
	if r == nil {
		return
	}
	if plane, ok := r.memoryPlane.(*FilesystemMemoryPlane); ok && plane != nil {
		plane.MemoryTaskFinished()
	}
}

// Tool returns a registered runtime tool by name. Realtime voice uses this to
// reuse the same recall_memory implementation and long-term store as the
// legacy agent while exposing its own smaller model-facing tool catalog.
func (r *Runtime) Tool(name string) (langtools.Tool, bool) {
	if r == nil || r.toolSnapshot() == nil {
		return nil, false
	}
	if tool, ok := r.toolSnapshot().Get(name); ok {
		return tool, true
	}
	if r.mcpClients != nil {
		for _, tool := range r.mcpClients.Tools() {
			if tool.Name() == name {
				return tool, true
			}
		}
	}
	return nil, false
}

func (r *Runtime) filterPhoneBridgeAgentTools(tools []langtools.Tool) []langtools.Tool {
	bridge := r.toolSnapshot().phoneBridge
	if bridge == nil {
		return slices.DeleteFunc(tools, func(tool langtools.Tool) bool {
			return tool != nil && tool.Name() == toolBridgeNotification
		})
	}
	bridge.SetConfiguredPlatform(r.devicePlatformFromState())
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	canQueryNotifications := bridge.bleCapabilities(ctx).NotificationQuery
	filtered := make([]langtools.Tool, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		if tool.Name() == toolBridgeNotification {
			if !canQueryNotifications {
				continue
			}
			tool = newNotificationCapabilityTool(tool, false, true)
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

func filterNamedTools(tools []langtools.Tool, names []string) []langtools.Tool {
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			allowed[name] = true
		}
	}
	filtered := make([]langtools.Tool, 0, len(names))
	for _, tool := range tools {
		if tool != nil && allowed[tool.Name()] {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func toolNamesFromTools(tools []langtools.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool == nil {
			continue
		}
		names = append(names, tool.Name())
	}
	return uniqueNonEmpty(names)
}

func wrapSessionRecallTelemetry(tools []langtools.Tool, counter *atomic.Int64) []langtools.Tool {
	if counter == nil {
		return tools
	}
	wrapped := make([]langtools.Tool, 0, len(tools))
	for _, tool := range tools {
		if tool != nil && tool.Name() == "recall_session_chunks" {
			wrapped = append(wrapped, &sessionRecallTelemetryTool{inner: tool, counter: counter})
			continue
		}
		wrapped = append(wrapped, tool)
	}
	return wrapped
}

type sessionRecallTelemetryTool struct {
	inner   langtools.Tool
	counter *atomic.Int64
}

func (t *sessionRecallTelemetryTool) Name() string {
	return t.inner.Name()
}

func (t *sessionRecallTelemetryTool) Description() string {
	return t.inner.Description()
}

func (t *sessionRecallTelemetryTool) ArgsSchema() map[string]any {
	if structured, ok := t.inner.(structuredInputTool); ok {
		return structured.ArgsSchema()
	}
	return nil
}

func (t *sessionRecallTelemetryTool) Call(ctx context.Context, input string) (string, error) {
	output, err := t.inner.Call(ctx, input)
	if err != nil {
		return "", err
	}
	if t.counter != nil {
		t.counter.Add(int64(countRecalledChunks(output)))
	}
	return output, nil
}

func (t *sessionRecallTelemetryTool) ReturnsVisualObservation() bool {
	if visual, ok := t.inner.(visualObservationTool); ok {
		return visual.ReturnsVisualObservation()
	}
	return false
}

// countRecalledChunks reports how many conversation chunks a recall_session_chunks
// call returned. Chunks only exist for spans already compacted out of the live
// transcript, so a non-zero count means the run consulted history it could no
// longer see directly.
func countRecalledChunks(output string) int {
	var payload struct {
		Results []struct {
			ChunkID string `json:"chunk_id"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(output), &payload); err != nil {
		return 0
	}
	return len(payload.Results)
}

type episodeMaintenancePlane interface {
	MemoryPlane
	commitEpisodeTrace(ctx context.Context, episode TaskEpisode) error
	commitEpisodeMaintenance(ctx context.Context, episode TaskEpisode)
}

func (r *Runtime) commitEpisodeBestEffort(recorder *EpisodeRecorder, runModel model.Model, input string, output string, metrics *RunMetrics, runErr error, promptCapture *telemetryPromptCapture, chunkRecalls *atomic.Int64, asyncMaintenance bool) {
	if recorder == nil || r.memoryPlane == nil {
		return
	}
	cfg := DefaultMemoryExtractionConfig()
	if r.memories != nil {
		cfg = r.memories.extraction
	} else if r.ConfigSnapshot().ConfigDir != "" {
		cfg = LoadMemoryExtractionConfig(r.ConfigSnapshot().ConfigDir)
	}
	tags := cfg.extractTagsFromText(input)
	entities := cfg.extractEntitiesFromText(input)
	episode := recorder.Finish(output, metrics, runErr, tags, entities)
	r.enrichEpisodeRuntimeTelemetry(&episode, runModel)
	enrichEpisodeChunkRecallTelemetry(&episode, chunkRecalls)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if asyncMaintenance {
		if plane, ok := r.memoryPlane.(episodeMaintenancePlane); ok {
			if err := plane.commitEpisodeTrace(ctx, episode); err != nil && r.logger != nil {
				r.logger.Warn("[memory] commit episode trace failed: %v", err)
				return
			}
			r.exportEpisodeBestEffort(episode, promptCapture)
			maintenanceParentCtx, started := r.episodeMaintenance.begin()
			if !started {
				return
			}
			go func() {
				defer r.episodeMaintenance.done()
				maintenanceCtx, maintenanceCancel := context.WithTimeout(maintenanceParentCtx, 10*time.Second)
				defer maintenanceCancel()
				plane.commitEpisodeMaintenance(maintenanceCtx, episode)
			}()
			return
		}
	}
	if err := r.memoryPlane.CommitEpisode(ctx, episode); err != nil && r.logger != nil {
		r.logger.Warn("[memory] commit episode failed: %v", err)
		return
	}
	r.exportEpisodeBestEffort(episode, promptCapture)
}

func (m *asyncRuntimeWork) begin() (context.Context, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return nil, false
	}
	if m.ctx == nil {
		m.ctx, m.cancel = context.WithCancel(context.Background())
	}
	m.wg.Add(1)
	return m.ctx, true
}

func (m *asyncRuntimeWork) done() {
	m.wg.Done()
}

func (m *asyncRuntimeWork) closeAndWait(ctx context.Context) error {
	m.mu.Lock()
	m.closing = true
	cancel := m.cancel
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if cancel != nil {
			cancel()
		}
		return nil
	case <-ctx.Done():
		if cancel != nil {
			cancel()
		}
		return ctx.Err()
	}
}

// enrichEpisodeChunkRecallTelemetry records how many times the run consulted
// compressed conversation history, so a run that answered from stale context
// can be told apart from one that recalled a chunk.
func enrichEpisodeChunkRecallTelemetry(episode *TaskEpisode, chunkRecalls *atomic.Int64) {
	if episode == nil || chunkRecalls == nil {
		return
	}
	if episode.Extra == nil {
		episode.Extra = map[string]interface{}{}
	}
	episode.Extra["session_chunks_recalled"] = chunkRecalls.Load()
}

func (r *Runtime) enrichEpisodeRuntimeTelemetry(episode *TaskEpisode, runModel model.Model) {
	if r == nil || episode == nil {
		return
	}
	cfg := r.ConfigSnapshot()
	if manager, ok := runModel.(*ModelManager); ok {
		cfg.Model = manager.config
	}
	if runModel == nil {
		runModel = r.models
	}
	enrichEpisodeTelemetry(episode, cfg)
	if extraString(episode.Extra, "runtime_id") == "" && r.runtimeID != "" {
		episode.Extra["runtime_id"] = r.runtimeID
	}
	contextWindow := r.contextWindowForModel(runModel)
	if contextWindow > 0 {
		episode.Extra["context_window"] = contextWindow
	}
	params, _ := episode.Extra["model_parameters"].(map[string]interface{})
	if len(params) == 0 {
		params = telemetryModelParametersFromModelConfig(cfg.Model)
	}
	if contextWindow > 0 {
		if params == nil {
			params = map[string]interface{}{}
		}
		params["context_window"] = contextWindow
	}
	if len(params) > 0 {
		episode.Extra["model_parameters"] = params
	}
}

func telemetryModelParametersFromModelConfig(cfg ModelConfig) map[string]interface{} {
	params := map[string]interface{}{}
	if cfg.Temperature != nil {
		params["temperature"] = *cfg.Temperature
	}
	if cfg.MaxResponseTokens > 0 {
		params["max_response_tokens"] = cfg.MaxResponseTokens
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

func (r *Runtime) exportEpisodeBestEffort(episode TaskEpisode, promptCapture *telemetryPromptCapture) {
	if !r.ConfigSnapshot().Telemetry.EnabledOrDefault() || strings.TrimSpace(episode.UserGoal) == "" {
		return
	}
	if r.ConfigSnapshot().ConfigDir == "" {
		return
	}
	exporter := NewEpisodeExporter(r.ConfigSnapshot().Telemetry, r.logger)
	promptCalls := promptCapture.Snapshot()
	episodesRoot := filepath.Join(r.ConfigSnapshot().ConfigDir, "memory", "episodes")
	episodeDir := EpisodeDirectory(episodesRoot, episode)
	timeout := r.ConfigSnapshot().Telemetry.UploadTimeoutOrDefault()
	parent := context.Background()
	drainOnClose := r.ConfigSnapshot().Telemetry.EnvironmentOrDefault() == "benchmark"
	if drainOnClose {
		var started bool
		parent, started = r.telemetryExports.begin()
		if !started {
			return
		}
	}
	go func() {
		if drainOnClose {
			defer r.telemetryExports.done()
		}
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		if err := exporter.ExportEpisodeDir(ctx, episodeDir, episode, promptCalls); err != nil {
			if r.logger != nil {
				r.logger.Warn("[telemetry] export episode %s failed: %v", episode.ID, err)
			}
		} else if drainOnClose && r.logger != nil {
			r.logger.Info("[telemetry] exported episode %s trace %s", episode.ID, telemetryTraceID(episode.ID))
		}
	}()
}

func (r *Runtime) buildAgentProfile(skills *SkillManager, availableTools []langtools.Tool, userProfile string) RoleProfile {
	return r.buildExecutionProfile(skills, availableTools, userProfile, false)
}

func (r *Runtime) buildExecutionProfile(skills *SkillManager, availableTools []langtools.Tool, userProfile string, guiWorker bool) RoleProfile {
	cfg := r.ConfigSnapshot()
	// Scheduled and benchmark runs also have a Worker execution folder,
	// but only GUI tasks need the full device-cli skill on every run.
	worker := guiWorker || r.executionFolder != ""
	headless := cfg.headlessBenchmark()
	var rules []string
	var preloadSkill string
	if headless {
		rules = []string{"No target device or companion app is connected. Use only the available tools and local files.", userInterventionRule}
	} else {
		rules = deviceCLIRoleRules()
		if guiWorker {
			preloadSkill = "device-cli"
		} else {
			rules = append(rules, "The device-cli skill holds further detail, such as split drags, clipboard routes, exit status and output formats. Read it with skill_read when a task needs that detail; the aico skill is not a substitute.")
		}
	}
	if !headless && !worker && r.userController != nil {
		rules = append(rules, "Handle ordinary requests yourself with the available tools, including device operations and routine lookups. Use create_agent_task only for work that should continue independently of this turn, such as an explicitly requested background task or a long-running independent lookup. For device-free lookups, and for work that needs only calendar, contacts, location or health data connected in the Aico App (state app_connected_apps), use kind=background. Updating an existing contact needs kind=gui. If background work reports that the App cannot be reached, create a kind=gui task for only the unfinished part. Name what was already created or deleted so it is not repeated, and if the result leaves a create in doubt, have the task check for it first. Do not delegate simply because a request needs tools or several steps. If a device command returns device_busy, tell the user the device is in use; do not retry in a loop, start duplicate work, or use another route to bypass the busy result. Do not duplicate work already underway; use the task coordination tools to check, update or cancel delegated work. Acceptance or progress is not completion. Report only what the final result confirms, including anything the user still needs to do.")
	}
	if cfg.supportsConact() {
		rules = append(rules, conactFoldRoleRule)
	}
	profile := buildProfile(
		AgentConfig{
			Instruction:  cfg.Instruction,
			Prompt:       cfg.Prompt,
			Locale:       cfg.LocaleOrDefault(),
			Timezone:     cfg.TimezoneOrDefault(),
			Worker:       worker,
			PreloadSkill: preloadSkill,
			Headless:     headless,
		},
		skills,
		availableTools,
		rules,
	)
	// A new session has no earlier section to keep, so on a read failure the
	// caller passes an empty profile; the next run's refresh adds it once the
	// read works.
	profile.SystemPrompt = withUserProfileSection(profile.SystemPrompt, userProfile)
	return profile
}

// runtimeCallbackHandler implements callbacks.Handler for streaming output and
// tool/agent observability.
type runtimeCallbackHandler struct {
	writer           io.Writer
	metrics          *RunMetrics
	startTime        time.Time
	firstTokenSeen   bool
	streamTokenSeen  bool
	streamLogEmitted bool
	streamErr        error
	logger           *Logger
	eventHandler     func(RunEvent)
	streamEmitter    *streamEventEmitter
	episodeID        string
	runtimeID        string
	requestID        string
	runID            string
	episode          *EpisodeRecorder
	mu               sync.Mutex
	pendingActions   []schema.AgentAction
	reasoningContent strings.Builder
	responseUsage    *messages.Usage
}

func (h *runtimeCallbackHandler) HandleText(ctx context.Context, text string) {
	if h.writer != nil {
		h.writer.Write([]byte(text))
	}
}

func (h *runtimeCallbackHandler) HandleLLMStart(ctx context.Context, prompts []string) {}

func (h *runtimeCallbackHandler) HandleLLMGenerateContentStart(ctx context.Context, ms []llms.MessageContent) {
	h.mu.Lock()
	h.responseUsage = nil
	h.mu.Unlock()
}

// HandleModelTurnStart reports that the agent loop is waiting on the model.
func (h *runtimeCallbackHandler) HandleModelTurnStart(ctx context.Context, observingScreen bool) {
	recordWorkerObservation(ctx, "worker.model_started")
	h.emitRunEvent(RunEvent{Type: runEventModelTurnStart, EpisodeID: h.episodeID, ObservingScreen: observingScreen, Timestamp: time.Now()})
}

func (h *runtimeCallbackHandler) HandleLLMGenerateContentEnd(ctx context.Context, res *llms.ContentResponse) {
	recordUsageMetrics(h.metrics, res)
	if res != nil && len(res.Choices) > 0 && res.Choices[0] != nil {
		h.mu.Lock()
		h.responseUsage = messages.UsageFromGenerationInfo(res.Choices[0].GenerationInfo)
		h.mu.Unlock()
	}
}

func (h *runtimeCallbackHandler) currentResponseUsage() *messages.Usage {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.responseUsage == nil {
		return nil
	}
	usage := *h.responseUsage
	return &usage
}

// recordModelCallMetrics reports whether the call still needs a cost estimate.
func recordModelCallMetrics(metrics *RunMetrics, res *llms.ContentResponse, startedAt time.Time) bool {
	if metrics == nil {
		return false
	}
	metrics.LLMCalls++
	metrics.LLMTimeMs += float64(time.Since(startedAt)) / float64(time.Millisecond)
	needsEstimate := false
	if cost, ok := providerResponseCostUSD(res); ok {
		metrics.costReportedCalls++
		metrics.reportedCostUSD += cost
	} else if cost, ok := telemetryCostDetails(res)["total"]; ok {
		metrics.costFallbackCalls++
		metrics.fallbackCostUSD += cost
	} else {
		needsEstimate = true
	}
	// One unpriced call makes the whole task's cost unknown. Never export a
	// partial sum as a complete task bill, including after subsequent calls.
	metrics.CostUSD = nil
	metrics.CostSource = ""
	if metrics.costReportedCalls == metrics.LLMCalls && !math.IsInf(metrics.reportedCostUSD, 0) {
		cost := metrics.reportedCostUSD
		metrics.CostUSD = &cost
		metrics.CostSource = "provider_reported"
	}
	return needsEstimate
}

func providerResponseCostUSD(res *llms.ContentResponse) (float64, bool) {
	if res == nil || len(res.Choices) == 0 || res.Choices[0] == nil {
		return 0, false
	}
	return providerCostUSD(res.Choices[0].GenerationInfo)
}

func providerCostUSD(info map[string]any) (float64, bool) {
	for _, key := range []string{"cost_usd", "total_cost", "cost"} {
		if value, exists := info[key]; exists {
			return costMetricFloat(value)
		}
	}
	// Both components are required; estimated_cost is deliberately excluded.
	input, inputOK := costMetricFloat(firstMapValue(info, "input_cost", "prompt_cost"))
	output, outputOK := costMetricFloat(firstMapValue(info, "output_cost", "completion_cost"))
	total := input + output
	return total, inputOK && outputOK && !math.IsInf(total, 0)
}

// recordUsageMetrics reports whether this response supplied input and output usage.
func recordUsageMetrics(metrics *RunMetrics, res *llms.ContentResponse) bool {
	if res == nil || metrics == nil || len(res.Choices) == 0 || res.Choices[0] == nil {
		return false
	}
	info := res.Choices[0].GenerationInfo

	// A single run makes several LLM calls (planner, executor, verifier, and any
	// tool-assisted iterations). Accumulate token counts across calls so the run
	// metrics reflect the whole run rather than only the last call. LastPromptTokens
	// keeps the largest single-call prompt size for the compression heuristic.
	input, hasInput := util.UsageMetricInt(info["prompt_tokens"])
	output, hasOutput := util.UsageMetricInt(info["completion_tokens"])
	if hasInput {
		metrics.PromptTokens += input
		metrics.LastPromptTokens = max(metrics.LastPromptTokens, input)
	}
	if hasOutput {
		metrics.CompletionTokens += output
	}
	if v, ok := util.UsageMetricInt(info["total_tokens"]); ok {
		metrics.TotalTokens += v
	}
	if v, ok := util.UsageMetricInt(info["cached_tokens"]); ok {
		metrics.CachedPromptTokens += v
	}
	if v, ok := util.UsageMetricInt(info["reasoning_tokens"]); ok {
		metrics.ReasoningTokens += v
	}
	return hasInput && hasOutput && input >= 0 && output >= 0 && (input > 0 || output > 0)
}

func (h *runtimeCallbackHandler) HandleLLMError(ctx context.Context, err error) {}

func (h *runtimeCallbackHandler) HandleChainStart(ctx context.Context, inputs map[string]any) {}

func (h *runtimeCallbackHandler) HandleChainEnd(ctx context.Context, outputs map[string]any) {}

func (h *runtimeCallbackHandler) HandleChainError(ctx context.Context, err error) {}

func (h *runtimeCallbackHandler) HandleToolStart(ctx context.Context, input string) {}

// emitRunEvent forwards a run event to the subscribed handler. Run events are
// live UI/telemetry signals; presentation consumers record them independently
// of the Episode trace and ContextManager transcript.
func (h *runtimeCallbackHandler) emitRunEvent(event RunEvent) {
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	if event.EpisodeID == "" {
		event.EpisodeID = h.episodeID
	}
	if h.eventHandler != nil {
		h.eventHandler(event)
	}
	if h.streamEmitter != nil {
		h.streamEmitter.emitRunEvent(context.Background(), event)
	}
}

func (h *runtimeCallbackHandler) HandleAssistantOutput(ctx context.Context, content string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	reasoning := h.ReasoningContent()
	if h.logger != nil {
		h.logger.Info("Assistant output: %s", truncateForLog(content, 1000))
	}
	h.emitRunEvent(RunEvent{
		Type:             "assistant_output",
		Role:             "assistant",
		EpisodeID:        h.episodeID,
		Content:          content,
		ReasoningContent: reasoning,
		Usage:            h.currentResponseUsage(),
		Timestamp:        time.Now(),
	})
}

func (h *runtimeCallbackHandler) HandleToolEnd(ctx context.Context, output string) {
	if h.logger != nil {
		h.logger.Info("Tool result: %s", truncateForLog(output, 240))
	}
	action, ok := h.popPendingAction()
	if ok {
		h.emitRunEvent(RunEvent{
			Type:       "tool_result",
			EpisodeID:  h.episodeID,
			ToolCallID: action.ToolID,
			ToolName:   action.Tool,
			ToolInput:  normalizeToolInput(action.ToolInput),
			Content:    output,
			Timestamp:  time.Now(),
		})
	}
}

func (h *runtimeCallbackHandler) HandleToolError(ctx context.Context, err error) {
	if h.logger != nil {
		h.logger.Error("Tool error: %v", err)
	}
	action, ok := h.popPendingAction()
	if ok {
		var toolErr *ToolError
		if !errors.As(err, &toolErr) {
			toolErr = NewToolError(CodeToolExecutionFailed, err.Error())
		}
		content := toolErr.Message
		h.emitRunEvent(RunEvent{
			Type:       "tool_result",
			EpisodeID:  h.episodeID,
			ToolCallID: action.ToolID,
			ToolName:   action.Tool,
			ToolInput:  normalizeToolInput(action.ToolInput),
			Content:    content,
			Timestamp:  time.Now(),
			IsError:    true,
			ToolError:  cloneToolError(toolErr),
		})
	}
}

func (h *runtimeCallbackHandler) HandleNamedToolStart(ctx context.Context, name, input string) {}

func (h *runtimeCallbackHandler) HandleNamedToolEnd(ctx context.Context, name, input, output string) {
	input = normalizeToolInput(input)
	if h.logger != nil {
		h.logger.Info("Tool result: name=%s output=%s", name, truncateForLog(output, 240))
	}
	h.removePendingAction(name, input)
	h.emitRunEvent(RunEvent{
		Type:      "tool_result",
		EpisodeID: h.episodeID,
		ToolName:  name,
		ToolInput: input,
		Content:   output,
		Timestamp: time.Now(),
	})
}

func (h *runtimeCallbackHandler) HandleNamedToolError(ctx context.Context, name, input string, err error) {
	input = normalizeToolInput(input)
	if h.logger != nil {
		h.logger.Error("Tool error: name=%s err=%v", name, err)
	}
	var toolErr *ToolError
	if !errors.As(err, &toolErr) {
		toolErr = NewToolError(CodeToolExecutionFailed, err.Error())
	}
	content := toolErr.Message
	h.removePendingAction(name, input)
	h.emitRunEvent(RunEvent{
		Type:      "tool_result",
		EpisodeID: h.episodeID,
		ToolName:  name,
		ToolInput: input,
		Content:   content,
		Timestamp: time.Now(),
		IsError:   true,
		ToolError: cloneToolError(toolErr),
	})
}

func (h *runtimeCallbackHandler) HandleToolCallStart(ctx context.Context, call ToolCall) {
	content := strings.TrimSpace(call.Content)
	if h.logger != nil {
		if content != "" {
			h.logger.Info("Tool call: name=%s input=%s content=%s",
				call.Spec.Name, truncateForLog(call.Input, 240), truncateForLog(content, 240))
		} else {
			h.logger.Info("Tool call: name=%s input=%s",
				call.Spec.Name, truncateForLog(call.Input, 240))
		}
	}
	h.emitRunEvent(RunEvent{
		Type:       runEventToolCall,
		EpisodeID:  h.episodeID,
		ToolCallID: call.Action.ToolID,
		ToolName:   call.Spec.Name,
		ToolInput:  call.Input,
		Content:    content,
		Usage:      h.currentResponseUsage(),
		Timestamp:  time.Now(),
	})
}

func (h *runtimeCallbackHandler) HandleToolProgress(ctx context.Context, call ToolCall, progress ToolProgress) {
	if h == nil {
		return
	}
	h.emitRunEvent(RunEvent{
		Type:        runEventToolProgress,
		EpisodeID:   h.episodeID,
		ToolCallID:  call.Action.ToolID,
		ToolName:    call.Spec.Name,
		ToolInput:   call.Input,
		ProgressKey: progress.Key,
		Timestamp:   time.Now(),
	})
}

func (h *runtimeCallbackHandler) BeforeToolCall(ctx context.Context, call ToolCall) (ToolResult, bool) {
	return DefaultBeforeToolCall(ctx, call)
}

func (h *runtimeCallbackHandler) AfterToolCall(ctx context.Context, call ToolCall, result ToolResult) ToolResult {
	return DefaultAfterToolCall(ctx, call, result)
}

func (h *runtimeCallbackHandler) HandleToolCallResult(ctx context.Context, call ToolCall, result ToolResult) {
	output := publicToolResultContent(result)
	logOutput := result.EventOutput()
	toolError := cloneToolError(result.Error)
	// A shell can carry the same private data as the underlying Bridge tool.
	if result.containsPrivateDeviceData() {
		output, logOutput = sensitiveToolResultRedaction, sensitiveToolResultRedaction
		if toolError != nil {
			toolError.Message = sensitiveToolResultRedaction
			toolError.Details = nil
		}
	}
	if h.logger != nil {
		if result.IsError() {
			h.logger.Error("Tool result: name=%s output=%s", call.Spec.Name, truncateForLog(logOutput, 240))
		} else {
			h.logger.Info("Tool result: name=%s output=%s", call.Spec.Name, truncateForLog(logOutput, 240))
		}
	}
	h.emitRunEvent(RunEvent{
		Type:       "tool_result",
		EpisodeID:  h.episodeID,
		ToolCallID: call.Action.ToolID,
		ToolName:   call.Spec.Name,
		ToolInput:  call.Input,
		Content:    output,
		Timestamp:  time.Now(),
		IsError:    result.IsError(),
		ToolError:  toolError,

		liveActivityHandled: result.liveActivityHandled,
	})
}

func publicToolResultContent(result ToolResult) string {
	originalChars := utf8.RuneCountInString(result.Output)
	if result.SummaryTruncated && originalChars > maxPublicToolResultRunes {
		return fmt.Sprintf("[Large tool result omitted from public history (%d chars)]", originalChars)
	}
	return result.EventOutput()
}

func (h *runtimeCallbackHandler) HandleAgentAction(ctx context.Context, action schema.AgentAction) {
	content := toolContentFromAction(action)
	if h.logger != nil {
		if content != "" {
			h.logger.Info("Tool call: name=%s input=%s content=%s",
				action.Tool, truncateForLog(action.ToolInput, 240), truncateForLog(content, 240))
		} else {
			h.logger.Info("Tool call: name=%s input=%s",
				action.Tool, truncateForLog(action.ToolInput, 240))
		}
	}
	h.pushPendingAction(action)
	h.emitRunEvent(RunEvent{
		Type:       runEventToolCall,
		EpisodeID:  h.episodeID,
		ToolCallID: action.ToolID,
		ToolName:   action.Tool,
		ToolInput:  action.ToolInput,
		Content:    content,
		Timestamp:  time.Now(),
	})
}

func (h *runtimeCallbackHandler) HandleAgentFinish(ctx context.Context, finish schema.AgentFinish) {}

func (h *runtimeCallbackHandler) HandleRoleOutput(ctx context.Context, role, content, reasoning string) {
	content = strings.TrimSpace(content)
	reasoning = strings.TrimSpace(reasoning)
	if h.logger != nil {
		debugText := content
		if reasoning != "" {
			debugText = reasoning + "\n" + content
		}
		h.logger.Info("Role output: role=%s content=%s", role, truncateForLog(debugText, 1000))
	}
	if reasoning != "" {
		h.setReasoningContent(reasoning)
	}
	h.emitRunEvent(RunEvent{
		Type:             "role_output",
		Role:             role,
		EpisodeID:        h.episodeID,
		Content:          content,
		ReasoningContent: reasoning,
		Timestamp:        time.Now(),
	})
}

func (h *runtimeCallbackHandler) HandleStreamingReasoning(ctx context.Context, chunk []byte) {
	if h == nil || len(chunk) == 0 {
		return
	}
	h.mu.Lock()
	h.reasoningContent.Write(chunk)
	h.mu.Unlock()
	h.emitRunEvent(RunEvent{
		Type:      runEventReasoningDelta,
		Role:      "assistant",
		EpisodeID: h.episodeID,
		// Delta events carry only the newly received chunk. The accumulated
		// reasoning is retained in reasoningContent for the final assistant event.
		ReasoningContent: string(chunk),
		Timestamp:        time.Now(),
	})
}

func (h *runtimeCallbackHandler) StreamingReasoningEnabled() bool {
	return h != nil && h.eventHandler != nil
}

func (h *runtimeCallbackHandler) ResetStreamingReasoning(ctx context.Context) {
	if h == nil {
		return
	}
	h.mu.Lock()
	hadReasoning := h.reasoningContent.Len() > 0
	h.reasoningContent.Reset()
	h.mu.Unlock()
	if hadReasoning {
		h.emitRunEvent(RunEvent{
			Type:      runEventReasoningReset,
			EpisodeID: h.episodeID,
			Timestamp: time.Now(),
		})
	}
}

func (h *runtimeCallbackHandler) ReasoningContent() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.TrimSpace(h.reasoningContent.String())
}

func (h *runtimeCallbackHandler) setReasoningContent(reasoning string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.reasoningContent.Reset()
	h.reasoningContent.WriteString(reasoning)
	h.mu.Unlock()
}

func (h *runtimeCallbackHandler) HandleSteerMessage(ctx context.Context, steer RunSteerMessage) {
	if steer.Timestamp.IsZero() {
		steer.Timestamp = time.Now()
	}
	if h.episode != nil {
		h.episode.RecordEvent(TaskEpisodeEvent{
			Type:    "steer",
			Role:    "user",
			Content: steer.Content,
			Ts:      steer.Timestamp.UTC().Format(time.RFC3339Nano),
		})
	}
	h.emitRunEvent(RunEvent{
		Type:      "steer",
		EpisodeID: h.episodeID,
		Content:   steer.Content,
		Timestamp: steer.Timestamp,
	})
}

func (h *runtimeCallbackHandler) HandleRetrieverStart(ctx context.Context, query string) {}

func (h *runtimeCallbackHandler) HandleRetrieverEnd(ctx context.Context, query string, documents []schema.Document) {
}

func (h *runtimeCallbackHandler) HandleStreamingFunc(ctx context.Context, chunk []byte) {
	if h.streamEmitter != nil {
		h.streamEmitter.emitTextDelta(ctx, string(chunk))
	}
	if h.writer != nil && !h.streamingFailed() {
		if _, err := h.writer.Write(chunk); err != nil {
			h.recordStreamError(err)
		} else if streamWriterEmitted(h.writer) {
			if h.recordStreamToken() {
				h.logStreamEmitted(ctx, chunk)
			}
		}
	}

	// Record first token time
	h.recordFirstToken()
}

func (h *runtimeCallbackHandler) ResetStreaming(ctx context.Context) {
	resetStreamWriterState(h.writer)
	// Drop any text the previous turn streamed that the writer buffered but
	// never emitted, so residual content cannot leak into this turn.
	resetStreamBuffer(h.writer)
	h.mu.Lock()
	h.streamTokenSeen = false
	h.streamLogEmitted = false
	h.streamErr = nil
	h.mu.Unlock()
}

type streamStateResetter interface {
	ResetStreamState()
}

type streamOutputTracker interface {
	StreamEmitted() bool
}

type streamResponseFinisher interface {
	FinishResponse() bool
}

func resetStreamWriterState(writer io.Writer) {
	resetter, ok := writer.(streamStateResetter)
	if !ok {
		return
	}
	resetter.ResetStreamState()
}

func resetStreamBuffer(writer io.Writer) {
	if resetter, ok := writer.(ttsBufferResetter); ok {
		resetter.ResetBuffer()
	}
}

func finishStreamWriterResponse(writer io.Writer) bool {
	finisher, ok := writer.(streamResponseFinisher)
	if !ok {
		return false
	}
	return finisher.FinishResponse()
}

func streamWriterEmitted(writer io.Writer) bool {
	tracker, ok := writer.(streamOutputTracker)
	if !ok {
		return true
	}
	return tracker.StreamEmitted()
}

func (h *runtimeCallbackHandler) FinishStreamingResponse(context.Context) {
	finishStreamWriterResponse(h.writer)
}

func (h *runtimeCallbackHandler) AbortStreamingResponse(context.Context) {
	resetStreamBuffer(h.writer)
	resetStreamWriterState(h.writer)
	if h.streamEmitter != nil {
		h.streamEmitter.emit(context.Background(), stream.EventStreamDiscontinuity, stream.VisibilityUser,
			map[string]string{"state": "interrupted"}, nil)
	}
}

func (h *runtimeCallbackHandler) recordFirstToken() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.firstTokenSeen {
		return
	}
	h.firstTokenSeen = true
	if h.metrics != nil {
		h.metrics.FirstTokenTime = float64(time.Since(h.startTime).Milliseconds())
	}
}

func (h *runtimeCallbackHandler) recordStreamToken() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.streamErr != nil {
		return false
	}
	first := !h.streamTokenSeen
	h.streamTokenSeen = true
	return first
}

func (h *runtimeCallbackHandler) streamingFailed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streamErr != nil
}

func (h *runtimeCallbackHandler) recordStreamError(err error) {
	if err == nil {
		return
	}
	h.mu.Lock()
	firstErr := h.streamErr == nil
	if firstErr {
		h.streamErr = err
	}
	h.streamTokenSeen = false
	h.mu.Unlock()
	if firstErr && h.logger != nil {
		h.logger.Warn("Stream writer failed; continuing without streaming output: %v", err)
	}
}

func (h *runtimeCallbackHandler) logStreamEmitted(ctx context.Context, chunk []byte) {
	if h == nil || h.logger == nil {
		return
	}
	h.mu.Lock()
	if h.streamLogEmitted {
		h.mu.Unlock()
		return
	}
	h.streamLogEmitted = true
	requestID := h.requestID
	runID := h.runID
	h.mu.Unlock()

	role := telemetryRoleFromContext(ctx)
	if role == "" {
		role = "post_parse"
	}
	h.logger.Info("Stream emitted: role=%s chunk_len=%d chunk=%s request_id=%s run_id=%s",
		role, len(chunk), truncateForLog(string(chunk), 120), requestID, runID)
}

var _ callbacks.Handler = (*runtimeCallbackHandler)(nil)

func (h *runtimeCallbackHandler) pushPendingAction(action schema.AgentAction) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pendingActions = append(h.pendingActions, action)
}

func (h *runtimeCallbackHandler) popPendingAction() (schema.AgentAction, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pendingActions) == 0 {
		return schema.AgentAction{}, false
	}
	action := h.pendingActions[0]
	h.pendingActions = h.pendingActions[1:]
	return action, true
}

func (h *runtimeCallbackHandler) removePendingAction(name, input string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	normalizedInput := normalizeToolInput(input)
	for i, action := range h.pendingActions {
		if strings.EqualFold(action.Tool, name) && normalizeToolInput(action.ToolInput) == normalizedInput {
			h.pendingActions = append(h.pendingActions[:i], h.pendingActions[i+1:]...)
			return
		}
	}
}

func normalizeToolInput(input string) string {
	return strings.TrimSuffix(input, "\nObservation:")
}

func truncateForLog(text string, max int) string {
	if max <= 0 || text == "" {
		return text
	}
	if utf8.RuneCountInString(text) <= max {
		return text
	}
	runes := []rune(text)
	return string(runes[:max]) + "..."
}

func buildLLMProfileFn(models model.Model) ProfileFn {
	return func(ctx context.Context, entries []ProfileEntry) string {
		var input strings.Builder
		for _, e := range entries {
			input.WriteString(fmt.Sprintf("[%s] %s\n", e.Type, e.Content))
		}
		if input.Len() == 0 {
			return ""
		}
		prompt := `Based on the following memory entries about a user, synthesize a concise user profile.
Rules:
- Only include information directly about the user (identity, role, preferences, habits, rules they set).
- Discard transient facts, one-time events, or information not useful for future interactions.
- Group related information under clear headings.
- Keep it concise — no more than 10 lines total.
- Write in the same language as the entries.
- Output markdown starting with "# User Profile".

Memory entries:
` + input.String()
		result, err := llms.GenerateFromSinglePrompt(ctx, workflowModel(models), prompt, llms.WithMaxTokens(400))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(result)
	}
}

// Close releases resources held by the runtime
func (r *Runtime) Close() error {
	r.closeCoordinatePointerRecovery()
	if r.userController != nil {
		r.userController.Close()
	}
	r.workerSessionsMu.Lock()
	var workerIDs []string
	for id := range r.workerSessions {
		workerIDs = append(workerIDs, id)
	}
	r.workerSessionsMu.Unlock()
	for _, id := range workerIDs {
		r.ReleaseWorker(id)
	}
	r.workerCleanup.Wait()
	if r.mcpClients != nil {
		r.mcpClients.Close()
	}
	r.stopProactiveFeed()
	if r.routines != nil {
		r.routines.Close()
	}
	defer removeShellScreenshotExports()
	r.StopSpeakerModels()
	r.StopConfigReloads()
	setUIGroundingResident(false)
	if r.phoneBridge != nil {
		r.phoneBridge.Close()
	}
	maintenanceCtx, maintenanceCancel := context.WithTimeout(context.Background(), runtimeEpisodeMaintenanceTimeout)
	if err := r.episodeMaintenance.closeAndWait(maintenanceCtx); err != nil && r.logger != nil {
		r.logger.Error("episode maintenance drain on close: %v", err)
	}
	maintenanceCancel()
	// Benchmark workers exit immediately after each attempt, so retain their
	// execution evidence before container teardown. Ordinary runtimes keep the
	// existing best-effort export and non-blocking telemetry shutdown behavior.
	if r.ConfigSnapshot().Telemetry.EnvironmentOrDefault() == "benchmark" {
		telemetryCtx, telemetryCancel := context.WithTimeout(context.Background(), runtimeTelemetryDrainTimeout)
		if err := r.telemetryExports.closeAndWait(telemetryCtx); err != nil && r.logger != nil {
			r.logger.Warn("[telemetry] drain on close: %v", err)
		}
		telemetryCancel()
	}
	if plane, ok := r.memoryPlane.(*FilesystemMemoryPlane); ok {
		plane.memoryWorkerMu.Lock()
		worker, docs := plane.memoryWorker, plane.docsProcessor
		plane.docsProcessor = nil
		plane.afterNotificationMemory = nil
		plane.memoryWorkerMu.Unlock()
		if worker != nil && docs != nil {
			worker.RemoveProcessor(docs)
		}
		plane.StopEpisodeMemory()
		plane.StopNotificationMemory()
	}
	r.taskManagerMu.Lock()
	tasks := r.taskManager
	r.taskManagerMu.Unlock()
	if tasks != nil {
		tasks.Close()
	}
	if r.storageMonitor != nil {
		r.storageMonitor.Stop()
	}
	if r.storage != nil {
		r.storage.Stop()
	}
	if r.mergeWorker != nil {
		r.mergeWorker.Stop()
	}
	if r.profileDebouncer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := r.profileDebouncer.Flush(ctx); err != nil && r.logger != nil {
			r.logger.Error("profile debouncer flush on close: %v", err)
		}
		cancel()
	}
	if r.ttsManager != nil {
		ctx, cancel := context.WithTimeout(context.Background(), runtimeTTSCloseTimeout)
		if err := r.ttsManager.CloseContext(ctx); err != nil && r.logger != nil {
			r.logger.Warn("close TTS provider: %v", err)
		}
		cancel()
	}
	if r.logger != nil {
		r.logger.Info("Shutting down agent runtime")
		return r.logger.Close()
	}
	return nil
}
