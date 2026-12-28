package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/messages"
	"aico-agent/internal/agent/model"
	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"

	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
)

// Moonshot Kimi OpenAI-compatible endpoints. "kimi" targets the global site and
// "kimi-cn" targets the mainland China site.
const (
	moonshotGlobalBaseURL  = "https://api.moonshot.ai/v1"
	moonshotCNBaseURL      = "https://api.moonshot.cn/v1"
	deepseekBaseURL        = "https://api.deepseek.com"
	fakeModelContextWindow = 1_000_000
	defaultLLMHTTPTimeout  = 30 * time.Second
)

// Volcengine Ark (火山方舟) OpenAI-compatible endpoint for the Doubao models.
// Ark also exposes an Anthropic-protocol endpoint at /api/compatible, which this
// repo does not use: every Ark model here is reached through the shared
// openAICompatibleModel.
const arkBeijingBaseURL = "https://ark.cn-beijing.volces.com/api/v3"

type ModelManager struct {
	replacement     atomic.Pointer[ModelManager]
	config          ModelConfig
	proxy           ProxyConfig
	model           llms.Model
	helper          *ModelManager
	fastHelper      *adaptiveFastHelper
	modelMu         sync.Mutex
	bindingsMu      sync.Mutex
	runtimeBindings *ModelRuntimeBindings

	specMu                    sync.Mutex
	providerSpec              model.ModelSpec
	providerSpecLoaded        bool
	providerSpecFetchStarted  bool
	metadataHTTPClient        *http.Client
	providerMetadataCachePath string
	modelsDevURL              string
	rawHTTPLogDir             string
}

func (m *ModelManager) SetStorageMonitor(monitor *StorageMonitor) {
	if m == nil {
		return
	}
	if monitor == nil {
		m.bindings().SetStorageWriteGate(nil)
		return
	}
	m.bindings().SetStorageWriteGate(monitor)
}

type ModelManagerOption func(*ModelManager)

func WithProviderModelMetadataCachePath(path string) ModelManagerOption {
	return func(m *ModelManager) {
		m.providerMetadataCachePath = strings.TrimSpace(path)
	}
}

// WithModelsDevURL overrides the public models.dev catalog endpoint. It is
// primarily useful for deployments that proxy public metadata or tests that
// provide a deterministic catalog fixture.
func WithModelsDevURL(url string) ModelManagerOption {
	return func(m *ModelManager) {
		m.modelsDevURL = strings.TrimSpace(url)
	}
}

// WithProviderMetadataHTTPClient injects the HTTP client used for provider and
// models.dev metadata requests.
func WithProviderMetadataHTTPClient(client *http.Client) ModelManagerOption {
	return func(m *ModelManager) {
		m.metadataHTTPClient = client
	}
}

func WithLLMRawHTTPLogDir(path string) ModelManagerOption {
	return func(m *ModelManager) {
		m.rawHTTPLogDir = strings.TrimSpace(path)
	}
}

func NewModelManager(config ModelConfig, proxy ProxyConfig, opts ...ModelManagerOption) *ModelManager {
	m := &ModelManager{
		config:          config,
		proxy:           proxy,
		runtimeBindings: NewModelRuntimeBindings(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *ModelManager) SetSessionIDProvider(provider func() string) {
	if m == nil {
		return
	}
	m.bindings().SetSessionIDProvider(provider)
}

func (m *ModelManager) bindings() *ModelRuntimeBindings {
	m.bindingsMu.Lock()
	defer m.bindingsMu.Unlock()
	if m.runtimeBindings == nil {
		m.runtimeBindings = NewModelRuntimeBindings()
	}
	return m.runtimeBindings
}

func (m *ModelManager) get() (llms.Model, error) {
	m.modelMu.Lock()
	defer m.modelMu.Unlock()
	if m.model != nil {
		return m.model, nil
	}

	built, err := m.build()
	if err != nil {
		return nil, fmt.Errorf("build model: %w", err)
	}
	m.model = built
	return built, nil
}

func (m *ModelManager) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	if next := m.replacement.Load(); next != nil {
		return next.GenerateContent(ctx, messages, options...)
	}
	model, err := m.get()
	if err != nil {
		return nil, err
	}
	return withProviderRetry(ctx, defaultProviderRetryPolicy(), options, func(attemptCtx context.Context, attemptOptions []llms.CallOption) (*llms.ContentResponse, error) {
		if counter, ok := attemptCtx.Value(helperAttemptCounterKey{}).(*atomic.Int64); ok && counter != nil {
			counter.Add(1)
		}
		return model.GenerateContent(attemptCtx, messages, attemptOptions...)
	})
}

// GenerateContentFromMessageList preserves provider-specific transcript
// metadata through the runtime's ModelManager wrapper. Responses models need
// this path for opaque stateless output replay and previous_response_id
// chaining, and the native Gemini transport needs it to replay stored
// Interactions steps with their thought signatures; ordinary models fall back to
// the common LangChain message shape.
func (m *ModelManager) GenerateContentFromMessageList(ctx context.Context, messageList []messages.Message, options ...llms.CallOption) (*llms.ContentResponse, error) {
	if next := m.replacement.Load(); next != nil {
		return next.GenerateContentFromMessageList(ctx, messageList, options...)
	}
	model, err := m.get()
	if err != nil {
		return nil, err
	}
	return withProviderRetry(ctx, defaultProviderRetryPolicy(), options, func(attemptCtx context.Context, attemptOptions []llms.CallOption) (*llms.ContentResponse, error) {
		return generateFromMessageList(attemptCtx, model, messageList, attemptOptions...)
	})
}

func generateFromMessageList(ctx context.Context, m llms.Model, list []messages.Message, opts ...llms.CallOption) (*llms.ContentResponse, error) {
	if provider, ok := m.(interface {
		GenerateContentFromMessageList(context.Context, []messages.Message, ...llms.CallOption) (*llms.ContentResponse, error)
	}); ok {
		return provider.GenerateContentFromMessageList(ctx, list, opts...)
	}
	return m.GenerateContent(ctx, messages.ConvertMessageList(list), opts...)
}

func (m *ModelManager) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	if next := m.replacement.Load(); next != nil {
		return next.Call(ctx, prompt, options...)
	}
	model, err := m.get()
	if err != nil {
		return "", err
	}
	return withProviderRetry(ctx, defaultProviderRetryPolicy(), options, func(attemptCtx context.Context, attemptOptions []llms.CallOption) (string, error) {
		return model.Call(attemptCtx, prompt, attemptOptions...)
	})
}

func (m *ModelManager) CallOptions() []chains.ChainCallOption {
	if next := m.replacement.Load(); next != nil {
		return next.CallOptions()
	}
	options := make([]chains.ChainCallOption, 0, 2)
	if m.config.Temperature != nil {
		options = append(options, chains.WithTemperature(*m.config.Temperature))
	}
	if m.config.MaxResponseTokens > 0 {
		options = append(options, chains.WithMaxTokens(m.config.MaxResponseTokens))
	}
	return options
}

func (m *ModelManager) Spec() model.ModelSpec {
	if next := m.replacement.Load(); next != nil {
		return next.Spec()
	}
	return m.ownSpec()
}

// ownSpec is the spec of this manager's own configuration, without following
// a reload. A model built here keeps it, so its request limits match the
// configuration it was built from.
func (m *ModelManager) ownSpec() model.ModelSpec {
	spec, _ := LookupModelSpec(m.config.Provider, m.config.Model)

	explicitContextWindow := m.config.ContextWindow > 0
	explicitMaxOutput := m.config.ModelMaxOutputTokens > 0
	if explicitContextWindow {
		spec.ContextWindow = m.config.ContextWindow
	}
	if explicitMaxOutput {
		spec.MaxOutput = m.config.ModelMaxOutputTokens
	}
	if !explicitContextWindow && strings.EqualFold(m.config.Provider, "fake") && spec.ContextWindow <= 0 {
		spec.ContextWindow = fakeModelContextWindow
	}

	if m.needsProviderModelMetadataForSpec(spec) {
		providerSpec := m.cachedProviderModelSpec()
		if !explicitContextWindow && spec.ContextWindow <= 0 && providerSpec.ContextWindow > 0 {
			spec.ContextWindow = providerSpec.ContextWindow
		}
		if !explicitMaxOutput && spec.MaxOutput <= 0 && providerSpec.MaxOutput > 0 {
			spec.MaxOutput = providerSpec.MaxOutput
		}
		if spec.Reasoning == nil && providerSpec.Reasoning != nil {
			spec.Reasoning = providerSpec.Reasoning
		}
		if spec.API == "" {
			spec.API = providerSpec.API
		}
		if spec.APIShape == "" {
			spec.APIShape = providerSpec.APIShape
		}
	}

	// Native Anthropic requires max_tokens, so an unknown output limit still
	// sends anthropicFallbackMaxTokens. Expose it here so the input budget
	// reserves the same output the request sends.
	if spec.MaxOutput <= 0 && effectiveModelProviderType(m.config.Provider, m.config.BaseURL) == "anthropic" {
		spec.MaxOutput = anthropicFallbackMaxTokens
	}

	spec.Provider = m.config.Provider
	spec.Name = m.config.Model
	if spec.API == "" {
		spec.API = modelAPIEndpoint(m.config.Provider, m.config.BaseURL)
	}
	if spec.APIShape == "" {
		spec.APIShape = modelAPIShape(m.config.Provider, m.config.APIMode)
	}

	return spec
}

// SpecForModel resolves the capability metadata for an arbitrary model name.
// It is used by the configuration API for custom model entries; the active
// manager's context/output overrides are deliberately not carried over to the
// queried model. Local registry data remains available when the public catalog
// is unreachable.
func (m *ModelManager) SpecForModel(ctx context.Context, provider, modelName string) model.ModelSpec {
	if next := m.replacement.Load(); next != nil {
		return next.SpecForModel(ctx, provider, modelName)
	}
	provider = strings.TrimSpace(provider)
	modelName = strings.TrimSpace(modelName)
	if provider == "" || modelName == "" {
		return model.ModelSpec{}
	}

	cfg := ModelConfig{Provider: provider, Model: modelName}
	if m != nil {
		cfg.APIKey = m.config.APIKey
		cfg.BaseURL = m.config.BaseURL
	}
	// A named provider can be switched in the editor before the runtime is
	// reloaded. Do not accidentally use the previous provider's credentials or
	// endpoint when resolving public metadata for the new selection.
	if m == nil || !strings.EqualFold(strings.TrimSpace(m.config.Provider), provider) {
		cfg.APIKey = ""
		cfg.BaseURL = ""
	}

	proxy := ProxyConfig{}
	var opts []ModelManagerOption
	if m != nil {
		proxy = m.proxy
		opts = append(opts,
			WithModelsDevURL(m.modelsDevURL),
			WithProviderMetadataHTTPClient(m.metadataHTTPClient),
			WithProviderModelMetadataCachePath(m.providerMetadataCachePath),
		)
	}
	candidate := NewModelManager(cfg, proxy, opts...)
	spec, _ := LookupModelSpec(provider, modelName)
	if candidate.needsProviderModelMetadataForSpec(spec) {
		if cached, ok := candidate.readProviderModelSpecCache(); ok {
			spec = mergeModelSpecs(spec, cached)
		} else {
			if ctx == nil {
				ctx = context.Background()
			}
			remote, err := candidate.fetchProviderModelSpec(ctx)
			if err == nil {
				spec = mergeModelSpecs(spec, remote)
				if hasProviderModelSpecMetadata(remote) {
					_ = candidate.writeProviderModelSpecCache(remote)
				}
			}
		}
	}
	spec.Provider = provider
	spec.Name = modelName
	if spec.API == "" {
		spec.API = modelAPIEndpoint(provider, cfg.BaseURL)
	}
	if spec.APIShape == "" {
		spec.APIShape = modelAPIShape(provider, cfg.APIMode)
	}
	return spec
}

func modelAPIEndpoint(provider, baseURL string) string {
	if configured := strings.TrimRight(strings.TrimSpace(baseURL), "/"); configured != "" {
		return configured
	}
	switch normalizedProviderName(provider) {
	case "anthropic":
		return defaultAnthropicBaseURL
	case "openrouter":
		return "https://openrouter.ai/api/v1"
	case "openai":
		return "https://api.openai.com/v1"
	case CodexProvider:
		return codexBaseURL
	case "kimi":
		return moonshotGlobalBaseURL
	case "kimi-cn":
		return moonshotCNBaseURL
	case "volcengine":
		return arkBeijingBaseURL
	case "deepseek":
		return deepseekBaseURL
	case "gemini":
		// Both native modes share one root; there is no compatible endpoint.
		return geminiInteractionsBaseURL
	case "ollama":
		return "http://localhost:11434"
	default:
		return ""
	}
}

func modelAPIShape(provider, apiMode string) string {
	switch normalizedProviderName(provider) {
	case "anthropic":
		return "messages"
	case "ollama":
		return "ollama"
	case CodexProvider:
		return "responses"
	case "gemini":
		// Gemini only speaks Interactions here, including when api_mode is unset.
		return "interactions"
	}
	if normalized := normalizeModelAPIMode(apiMode); normalized == modelAPIModeResponses || normalized == modelAPIModeResponsesStateful {
		return "responses"
	}
	return "completions"
}

func (m *ModelManager) build() (llms.Model, error) {
	providerType := effectiveModelProviderType(m.config.Provider, m.config.BaseURL)
	definition, ok := lookupModelProviderDefinition(providerType)
	if !ok {
		return nil, fmt.Errorf("unsupported provider %q", m.config.Provider)
	}
	return definition.build(m.buildContext(), m.config)
}

func (m *ModelManager) buildContext() ModelBuildContext {
	var logger RawHTTPLogger
	if m.config.LogRawHTTP && strings.TrimSpace(m.rawHTTPLogDir) != "" {
		logger = newLLMRawHTTPLogger(m.rawHTTPLogDir, m.bindings())
	}
	return ModelBuildContext{
		HTTPClient:        newRetryHTTPClient(m.proxy),
		OllamaHTTPClient:  newRetryHTTPClient(m.proxy),
		RawHTTPLogger:     logger,
		SessionIDProvider: m.bindings().CurrentSessionID,
		PromptCachePolicy: m.cachedOpenRouterPromptCachePolicy(),
		ModelSpec:         m.ownSpec,
	}
}

func openRouterExplicitPromptCacheSupported(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	model = strings.TrimPrefix(model, "~")
	if idx := strings.Index(model, ":"); idx >= 0 {
		model = model[:idx]
	}
	switch {
	case strings.HasPrefix(model, "anthropic/"):
		return true
	}
	switch model {
	case "deepseek/deepseek-v3.2",
		"qwen/qwen3-max",
		"qwen/qwen-plus",
		"qwen/qwen3.6-plus",
		"qwen/qwen3-coder-plus",
		"qwen/qwen3-coder-flash":
		return true
	default:
		return false
	}
}

func openAICompatibleOptions(ctx ModelBuildContext, cfg ModelConfig) []openAICompatibleModelOption {
	var opts []openAICompatibleModelOption
	if ctx.RawHTTPLogger != nil {
		opts = append(opts, withOpenAICompatibleRawHTTPLogger(ctx.RawHTTPLogger))
	}
	if cfg.ReasoningEffort != "" {
		opts = append(opts, withOpenAICompatibleReasoningEffort(cfg.ReasoningEffort))
	}
	if cfg.Temperature != nil {
		opts = append(opts, withOpenAICompatibleTemperature(cfg.Temperature))
	}
	return opts
}

func resolveToken(cfg ModelConfig) string {
	return resolveProviderAPIKey(cfg.APIKey)
}

// retryTransport retries transient HTTP and transport failures with backoff.
type retryTransport struct {
	wrapped        http.RoundTripper
	maxRetries     int
	retryDelayBase time.Duration
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if state, ok := req.Context().Value(providerRetryContextKey{}).(*providerRetryAttempt); ok {
		// ModelManager retries the complete attempt, including response reads.
		// Retrying here as well would multiply the request budget.
		resp, err := providerretry.RoundTrip(t.wrapped, req, state.streamIdleTimeout)
		if resp != nil {
			state.statusCode = resp.StatusCode
			state.retryAfter = providerRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return resp, err
	}
	// Read body so we can replay it on retry
	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	var resp *http.Response
	var err error
	maxAttempts := t.maxRetries + 1

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		resp, err = t.wrapped.RoundTrip(req)
		if err != nil {
			if attempt == maxAttempts-1 || !shouldRetryTransportError(req.Context(), err) {
				if attempt > 0 {
					logging.Warnf("agent", "http_retry", "giving up after attempt %d/%d: %v", attempt+1, maxAttempts, err)
				}
				return resp, err
			}
			logging.Warnf("agent", "http_retry", "transport error on attempt %d/%d: %v", attempt+1, maxAttempts, err)
			if waitErr := t.waitBeforeRetry(req.Context(), attempt+1, maxAttempts); waitErr != nil {
				return resp, waitErr
			}
			continue
		}

		if !shouldRetryHTTPStatus(resp.StatusCode) {
			return resp, nil
		}

		// Read error body for logging, then close
		errBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		logging.Warnf("agent", "http_retry", "got retryable status %d on attempt %d/%d: %s", resp.StatusCode, attempt+1, maxAttempts, string(errBody))

		// On last attempt, return a reconstructed response
		if attempt == maxAttempts-1 {
			resp.Body = io.NopCloser(bytes.NewReader(errBody))
			return resp, nil
		}
		if waitErr := t.waitBeforeRetry(req.Context(), attempt+1, maxAttempts); waitErr != nil {
			return nil, waitErr
		}
	}

	return resp, err
}

func (t *retryTransport) waitBeforeRetry(ctx context.Context, retryNumber, maxAttempts int) error {
	delay := time.Duration(retryNumber) * t.retryDelayBase
	logging.Infof("agent", "http_retry", "retrying attempt %d/%d after %v", retryNumber+1, maxAttempts, delay)
	return sleepWithContext(ctx, delay)
}

func shouldRetryTransportError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return true
}

func shouldRetryHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusRequestTimeout || statusCode == http.StatusConflict ||
		statusCode == http.StatusTooManyRequests || statusCode >= 500 && statusCode < 600
}

func newRetryHTTPClient(proxy ProxyConfig) *http.Client {
	return &http.Client{
		Transport: &retryTransport{
			wrapped:        newProxyTransport(proxy),
			maxRetries:     5,
			retryDelayBase: 2 * time.Second,
		},
	}
}

func (m *ModelManager) newSession(cfg ModelConfig) *ModelManager {
	return NewModelManager(cfg, m.proxy, WithProviderModelMetadataCachePath(m.providerMetadataCachePath),
		WithModelsDevURL(m.modelsDevURL), WithProviderMetadataHTTPClient(m.metadataHTTPClient))
}

// A Worker owns its model client and session bindings, but should not start its
// first turn with the fallback budget when the foreground knows the limits.
func (m *ModelManager) forWorker(cfg ModelConfig) *ModelManager {
	if current := m.replacement.Load(); current != nil {
		m = current
	}
	worker := m.newSession(cfg)
	// A model reload can overlap the Worker's config snapshot.
	if m.providerModelSpecCacheKey() == worker.providerModelSpecCacheKey() {
		m.copyLoadedProviderSpec(worker)
	}
	return worker
}

func (m *ModelManager) sibling(cfg ModelConfig) *ModelManager {
	next := m.newSession(cfg)
	next.runtimeBindings = m.bindings()
	next.rawHTTPLogDir = m.rawHTTPLogDir
	return next
}

// Resolve at call time: tools and memory processors outlive config reloads.
// An injected model without a separate helper continues to handle both roles.
func workflowModel(main llms.Model) llms.Model {
	if helper := configuredHelper(main); helper != nil {
		// Expose only the standard transcript to a different model. A
		// fork must not replay the main model's provider continuation
		// IDs, thinking signatures or opaque reasoning items.
		return struct{ llms.Model }{helper}
	}
	return main
}

// Cache one helper per generation. Nil means reuse the caller's main model
// with its existing wrappers. A worker may already hold a pinned generation.
func configuredHelper(primary llms.Model) *ModelManager {
	current, ok := primary.(*ModelManager)
	if !ok || current == nil {
		return nil
	}
	if next := current.replacement.Load(); next != nil {
		current = next
	}
	main := current.config
	id := strings.TrimSpace(main.HelperModel)
	if id == "" || id == strings.TrimSpace(main.Model) {
		return nil
	}
	current.modelMu.Lock()
	defer current.modelMu.Unlock()
	if current.helper == nil {
		cfg := ModelConfig{
			Provider: main.Provider, BaseURL: main.BaseURL, APIKey: main.APIKey, codex: main.codex,
			APIMode: main.APIMode, LogRawHTTP: main.LogRawHTTP, Model: id,
		}
		applyModelTemperatureDefault(&cfg)
		applyModelReasoningEffortDefault(&cfg)
		current.helper = current.sibling(cfg)
	}
	return current.helper
}

// fastHelperModel routes latency-critical voice delegations, single-step
// verification, and synchronous helper checks with thinking disabled or pinned
// to the lowest supported effort, without altering offline memory and skill
// workflows that share workflowModel.
func fastHelperModel(main llms.Model) llms.Model {
	if helper := configuredAdaptiveFastHelper(main); helper != nil {
		return struct{ llms.Model }{helper}
	}
	return main
}

func configuredFastHelper(primary llms.Model) *ModelManager {
	if helper := configuredAdaptiveFastHelper(primary); helper != nil {
		return helper.currentManager()
	}
	return nil
}

// adaptiveFastHelper minimizes reasoning latency for routing calls across both
// cataloged models and unseen/new models. For models without known reasoning
// metadata it tries the provider's lowest-latency effort ladder once per model
// generation and caches the first accepted setting.
type adaptiveFastHelper struct {
	parent  *ModelManager
	base    ModelConfig
	efforts []string
	mu      sync.Mutex
	index   int
	active  *ModelManager
}

type helperAttemptCounterKey struct{}

// withHelperAttemptCounter attaches a counter incremented for every underlying
// provider request made by adaptiveFastHelper, including effort retries.
func withHelperAttemptCounter(ctx context.Context, count *atomic.Int64) context.Context {
	return context.WithValue(ctx, helperAttemptCounterKey{}, count)
}

func (h *adaptiveFastHelper) managerLocked() (*ModelManager, int) {
	idx := h.index
	if h.active == nil {
		cfg := h.base
		cfg.ReasoningEffort = h.efforts[idx]
		h.active = h.parent.sibling(cfg)
	}
	return h.active, idx
}

func (h *adaptiveFastHelper) currentManager() *ModelManager {
	h.mu.Lock()
	defer h.mu.Unlock()
	mgr, _ := h.managerLocked()
	return mgr
}

func (h *adaptiveFastHelper) GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error) {
	for {
		h.mu.Lock()
		mgr, idx := h.managerLocked()
		h.mu.Unlock()

		resp, err := mgr.GenerateContent(ctx, messages, options...)
		if err == nil || idx+1 >= len(h.efforts) || !isUnsupportedReasoningEffortError(err) {
			return resp, err
		}
		h.mu.Lock()
		if h.index == idx {
			prev := h.efforts[idx]
			h.index = idx + 1
			h.active = nil
			logging.Infof("agent", "models", "fast helper reasoning_effort=%q rejected for %s/%s; switching to %q",
				prev, h.base.Provider, h.base.Model, h.efforts[h.index])
		}
		h.mu.Unlock()
	}
}

func (h *adaptiveFastHelper) Call(ctx context.Context, prompt string, options ...llms.CallOption) (string, error) {
	return llms.GenerateFromSinglePrompt(ctx, h, prompt, options...)
}

func (h *adaptiveFastHelper) Spec() model.ModelSpec {
	return h.currentManager().Spec()
}

func (h *adaptiveFastHelper) CallOptions() []chains.ChainCallOption {
	return h.currentManager().CallOptions()
}

func configuredAdaptiveFastHelper(primary llms.Model) *adaptiveFastHelper {
	current, ok := primary.(*ModelManager)
	if !ok || current == nil {
		return nil
	}
	if next := current.replacement.Load(); next != nil {
		current = next
	}
	main := current.config
	id := strings.TrimSpace(main.HelperModel)
	if id == "" {
		id = strings.TrimSpace(main.Model)
	}
	if id == "" {
		return nil
	}
	cfg := ModelConfig{
		Provider: main.Provider, BaseURL: main.BaseURL, APIKey: main.APIKey, codex: main.codex,
		APIMode: main.APIMode, LogRawHTTP: main.LogRawHTTP, Model: id,
	}
	sameAsMain := cfg.Model == strings.TrimSpace(main.Model)
	if sameAsMain && main.Temperature != nil {
		cfg.Temperature = main.Temperature
	}
	applyModelTemperatureDefault(&cfg)
	var runtimeSpec model.ModelSpec
	if sameAsMain {
		runtimeSpec = current.cachedProviderModelSpec()
	}
	efforts := fastRoutingEffortCandidates(cfg, runtimeSpec)
	if sameAsMain && len(efforts) == 1 &&
		efforts[0] == strings.TrimSpace(main.ReasoningEffort) &&
		main.ReasoningBudgetTokens == 0 {
		return nil
	}
	current.modelMu.Lock()
	defer current.modelMu.Unlock()
	if current.fastHelper == nil {
		current.fastHelper = &adaptiveFastHelper{parent: current, base: cfg, efforts: efforts}
	}
	return current.fastHelper
}

func fastRoutingEffortCandidates(cfg ModelConfig, runtimeSpec model.ModelSpec) []string {
	spec, ok := LookupModelSpec(cfg.Provider, cfg.Model)
	if (!ok || spec.Reasoning == nil) && runtimeSpec.Reasoning != nil {
		spec = scopeModelSpecToProvider(cfg.Provider, runtimeSpec)
		ok = true
	}
	if ok && spec.Reasoning != nil {
		if !spec.Reasoning.Supported {
			return []string{""}
		}
		for _, effort := range spec.Reasoning.Efforts {
			if effort == "none" {
				return []string{"none"}
			}
		}
		if spec.Reasoning.CanDisable && (effectiveModelProviderType(cfg.Provider, cfg.BaseURL) == "anthropic" || len(spec.Reasoning.Efforts) == 0) {
			return []string{""}
		}
		if len(spec.Reasoning.Efforts) > 0 {
			return []string{spec.Reasoning.Efforts[0]}
		}
		return []string{""}
	}
	// Unknown or newly released model: use a provider-aware ladder so thinking
	// is minimized without maintaining a static per-model whitelist.
	switch effectiveModelProviderType(cfg.Provider, cfg.BaseURL) {
	case "anthropic", "fake", "ollama":
		return []string{""}
	case "gemini":
		return []string{"minimal", "low", ""}
	default:
		return []string{"none", "minimal", "low", ""}
	}
}

func isUnsupportedReasoningEffortError(err error) bool {
	var providerErr *ProviderHTTPError
	if !errors.As(err, &providerErr) {
		return false
	}
	if providerErr.StatusCode != http.StatusBadRequest && providerErr.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(providerErr.ProviderCode + " " + providerErr.Message + " " + providerErr.Body))
	if text == "" {
		return false
	}
	if strings.Contains(text, "image") || strings.Contains(text, "vision") || strings.Contains(text, "multimodal") {
		return false
	}
	if strings.Contains(text, "reasoning") || strings.Contains(text, "thinking") || strings.Contains(text, "effort") {
		return true
	}
	if strings.Contains(text, "response_format") || strings.Contains(text, "tool_choice") {
		return false
	}
	// Some gateways reject an effort enum value without naming the parameter.
	hasEffortEnum := strings.Contains(text, "'none'") || strings.Contains(text, `"none"`) ||
		strings.Contains(text, "'minimal'") || strings.Contains(text, `"minimal"`) ||
		strings.Contains(text, "'low'") || strings.Contains(text, `"low"`)
	return hasEffortEnum && (strings.Contains(text, "unsupported") || strings.Contains(text, "invalid") ||
		strings.Contains(text, "unknown") || strings.Contains(text, "unrecognized") || strings.Contains(text, "extra_forbidden"))
}

// A replacement retains the manager identity used by memory workers and tools.
// An in-flight request owns its old generation until that request returns.
func (m *ModelManager) replacementFor(cfg ModelConfig, configDir string) *ModelManager {
	next := m.sibling(cfg)
	if cfg.LogRawHTTP {
		next.rawHTTPLogDir = filepath.Join(configDir, "log")
	}
	return next
}

// generation returns the manager that currently serves requests, pinned: a
// reload stores its replacement on the root manager only, so the returned
// generation never forwards elsewhere. A caller holding it keeps one model,
// spec and set of call options for as long as it needs. Before the first
// reload the root serves requests itself, so it is cloned into a generation
// that the root then forwards to, which leaves its behavior unchanged.
func (m *ModelManager) generation() *ModelManager {
	if next := m.replacement.Load(); next != nil {
		return next
	}
	if m.replacement.CompareAndSwap(nil, m.cloneGeneration()) {
		return m.replacement.Load()
	}
	return m.replacement.Load()
}

func (m *ModelManager) cloneGeneration() *ModelManager {
	next := m.sibling(m.config)
	m.modelMu.Lock()
	next.model = m.model
	next.helper = m.helper
	m.modelMu.Unlock()
	m.copyLoadedProviderSpec(next)
	return next
}

// A pending fetch delivers only to its owner. A new manager must still be
// able to read the disk cache or start its own fetch on a miss.
func (m *ModelManager) copyLoadedProviderSpec(next *ModelManager) {
	m.specMu.Lock()
	defer m.specMu.Unlock()
	if m.providerSpecLoaded {
		next.providerSpec, next.providerSpecLoaded, next.providerSpecFetchStarted = m.providerSpec, true, true
	}
}

func (m *ModelManager) prepareReplacement(cfg ModelConfig, configDir string) (func(), error) {
	next := m.replacementFor(cfg, configDir)
	if _, err := next.get(); err != nil {
		return nil, err
	}
	return func() { next.prefetchProviderModelSpecIfNeeded(); m.replacement.Store(next) }, nil
}
func (m *ModelManager) replaceConfig(cfg ModelConfig, configDir string) {
	next := m.replacementFor(cfg, configDir)
	next.prefetchProviderModelSpecIfNeeded()
	m.replacement.Store(next)
}
