package agent

import (
	"aico-agent/internal/agent/model"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitForModelSpec(t *testing.T, mgr *ModelManager, want model.ModelSpec) model.ModelSpec {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for {
		got := mgr.Spec()
		if got.ContextWindow == want.ContextWindow && got.MaxOutput == want.MaxOutput {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("Spec() = %+v, want %+v", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Registry values are data; these cases cover only the name forms the lookup
// must normalize to the same entry.
func TestLookupModelSpecResolvesEquivalentModelNames(t *testing.T) {
	tests := []struct {
		name      string
		canonical [2]string
		variants  [][2]string
	}{
		{"provider prefix", [2]string{"openai", "gpt-5.5"}, [][2]string{{"openai", "openai/gpt-5.5"}}},
		{"case", [2]string{"openrouter", "google/gemini-3.5-flash"}, [][2]string{{"OpenRouter", "GOOGLE/Gemini-3.5-Flash"}}},
		{"claude 4 version separator", [2]string{"anthropic", "claude-opus-4-8"}, [][2]string{
			{"anthropic", "claude-opus-4.8"},
			{"anthropic", "anthropic/claude-opus-4.8"},
		}},
		{"claude 5 version separator", [2]string{"anthropic", "claude-sonnet-5-5"}, [][2]string{
			{"anthropic", "claude-sonnet-5.5"},
			{"openrouter", "anthropic/claude-sonnet-5.5"},
		}},
		{"self-hosted organization prefix", [2]string{"openai", "deepseek-v4.1-flash-1214"}, [][2]string{
			{"openai", "deepseek-ai/DeepSeek-V4.1-Flash-1214"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want, ok := LookupModelSpec(tt.canonical[0], tt.canonical[1])
			if !ok || want.ContextWindow == 0 {
				t.Fatalf("LookupModelSpec(%q, %q) = %+v, %v; want a registered spec", tt.canonical[0], tt.canonical[1], want, ok)
			}
			for _, variant := range tt.variants {
				got, ok := LookupModelSpec(variant[0], variant[1])
				if !ok || got.ContextWindow != want.ContextWindow || got.MaxOutput != want.MaxOutput {
					t.Errorf("LookupModelSpec(%q, %q) = %+v, %v; want same limits as %q", variant[0], variant[1], got, ok, tt.canonical[1])
				}
			}
		})
	}
}

func TestDeepSeekModelsDefaultToNonThinking(t *testing.T) {
	for _, id := range [][2]string{
		{"deepseek", "deepseek-flash"},
		{"openai", "deepseek-ai/DeepSeek-V4.1-Flash-1214"},
		{"openrouter", "deepseek/deepseek-v4.1-flash"},
		{"volcengine", "deepseek-v4-1-flash-261214"},
	} {
		modelName := id[1]
		spec, ok := LookupModelSpec(id[0], modelName)
		if !ok || spec.DefaultReasoningEffort == nil || *spec.DefaultReasoningEffort != "none" || spec.Reasoning == nil || !spec.Reasoning.Supported {
			t.Fatalf("%s spec = %+v, want default reasoning_effort none", modelName, spec)
		}
	}
}

// The V4.1 chat template rejects medium and minimal with HTTP 400, so the
// editor must not offer them.
func TestDeepSeekV41OmitsRejectedReasoningEfforts(t *testing.T) {
	spec, ok := LookupModelSpec("openai", "deepseek-ai/DeepSeek-V4.1-Flash-1214")
	if !ok || spec.Reasoning == nil || len(spec.Reasoning.Efforts) == 0 {
		t.Fatalf("spec = %+v, %v; want registered reasoning efforts", spec, ok)
	}
	for _, rejected := range []string{"medium", "minimal"} {
		if containsStringFold(spec.Reasoning.Efforts, rejected) {
			t.Errorf("efforts = %v, must not offer %q", spec.Reasoning.Efforts, rejected)
		}
	}
}

// Models without sampling control must not inherit the global 0.2 fallback.
func TestFixedTemperatureModelsPinDefault(t *testing.T) {
	for _, id := range [][2]string{
		{"openai", "gpt-6.2-sol"},
		{"anthropic", "claude-sonnet-5-5"},
		{"anthropic", "claude-opus-5"},
		{"kimi", "kimi-k3.1-pro"},
	} {
		cfg := ModelConfig{Provider: id[0], Model: id[1]}
		applyModelTemperatureDefault(&cfg)
		if !floatPtrEqual(cfg.Temperature, floatPtr(1)) {
			t.Errorf("%s temperature = %v, want 1", id[1], formatFloatPtr(cfg.Temperature))
		}
	}
}

func TestDeepSeekTextOnlyModelsAndExperimentalAliasesAreNotPredefined(t *testing.T) {
	for _, modelName := range []string{"deepseek-v4-pro", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp"} {
		if _, ok := LookupModelSpec("deepseek", modelName); ok {
			t.Errorf("LookupModelSpec(%q) unexpectedly returned a predefined spec", modelName)
		}
	}
}

func TestLookupModelSpecScopesNativeBudgetToAnthropic(t *testing.T) {
	native, ok := LookupModelSpec("anthropic", "claude-sonnet-4-6")
	if !ok || native.Reasoning == nil || native.Reasoning.BudgetTokensMin != 1024 {
		t.Fatalf("native spec = %+v, want Anthropic budget capability", native)
	}

	proxied, ok := LookupModelSpec("openrouter", "claude-sonnet-4-6")
	if !ok || proxied.Reasoning == nil {
		t.Fatalf("proxied spec = %+v, want effort capability", proxied)
	}
	if proxied.Reasoning.BudgetTokensMin != 0 || proxied.Reasoning.BudgetTokensMax != 0 || proxied.Reasoning.Mode != "effort" {
		t.Fatalf("proxied reasoning = %+v, want effort without native Anthropic budget", proxied.Reasoning)
	}
}

func TestLookupModelSpecClaudeEffortAndBudgetControls(t *testing.T) {
	spec, ok := LookupModelSpec("anthropic", "claude-sonnet-4-6")
	if !ok || spec.Reasoning == nil {
		t.Fatalf("expected Sonnet 4.6 reasoning metadata, got %+v", spec)
	}
	if spec.Reasoning.Mode != "effort" || spec.Reasoning.BudgetTokensMin != 1024 || !spec.Reasoning.CanDisable {
		t.Fatalf("Sonnet 4.6 reasoning = %+v, want effort + budget override", spec.Reasoning)
	}
}

func TestLookupModelSpecMarksNonReasoningModelsExplicitly(t *testing.T) {
	for _, test := range []struct{ provider, model string }{
		{"openai", "openai/gpt-4o"},
		{"openrouter", "anthropic/claude-3.5-sonnet"},
	} {
		spec, ok := LookupModelSpec(test.provider, test.model)
		if !ok || spec.Reasoning == nil || spec.Reasoning.Supported {
			t.Fatalf("%s reasoning = %+v, want explicit unsupported capability", test.model, spec.Reasoning)
		}
	}
}

func TestLookupModelSpecDoubaoSeedDefaults(t *testing.T) {
	spec, ok := LookupModelSpec("volcengine", "doubao-seed-2-1-pro-260628")
	if !ok {
		t.Fatalf("LookupModelSpec: expected ok for doubao-seed-2-1-pro-260628")
	}
	// Ark defaults to "high" effort when reasoning_effort is omitted, which
	// stalls streaming before the first content token. Pin a lighter default so
	// voice stays responsive; an explicit model.reasoning_effort still wins.
	if spec.DefaultReasoningEffort == nil {
		t.Fatal("DefaultReasoningEffort = nil, want \"low\"")
	}
	if *spec.DefaultReasoningEffort != "low" {
		t.Errorf("DefaultReasoningEffort = %q, want \"low\"", *spec.DefaultReasoningEffort)
	}
	// Unlike Kimi K3, Ark accepts any temperature, so the global default applies.
	if spec.DefaultTemperature != nil {
		t.Errorf("DefaultTemperature = %v, want nil (no model-imposed requirement)", *spec.DefaultTemperature)
	}
}

// TestLookupModelSpecGeminiTemperatureDefaults guards the Gemini 3 temperature
// pin. Google documents 1.0 as the default for these models and warns that a
// lower value may cause looping or degraded reasoning, so the spec must not fall
// through to the global 0.2 fallback. Gemini 2.5 has no documented constant and
// stays unpinned.
func TestLookupModelSpecGeminiTemperatureDefaults(t *testing.T) {
	tests := []struct {
		provider string
		model    string
		want     *float64
	}{
		{provider: "gemini", model: "gemini-3.8-flash", want: floatPtr(1)},
		{provider: "gemini", model: "gemini-3.7-flash", want: floatPtr(1)},
		{provider: "gemini", model: "gemini-3.6-flash", want: floatPtr(1)},
		{provider: "gemini", model: "gemini-3.5-flash", want: floatPtr(1)},
		{provider: "gemini", model: "gemini-3.5-pro", want: floatPtr(1)},
		// Routed through OpenRouter the pin must survive the provider-prefixed id.
		{provider: "openrouter", model: "google/gemini-3.8-flash", want: floatPtr(1)},
		{provider: "gemini", model: "gemini-2.5-flash", want: nil},
		{provider: "gemini", model: "gemini-2.5-pro", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.provider+"/"+tt.model, func(t *testing.T) {
			spec, ok := LookupModelSpec(tt.provider, tt.model)
			if !ok {
				t.Fatalf("LookupModelSpec(%q, %q): expected ok", tt.provider, tt.model)
			}
			if !floatPtrEqual(spec.DefaultTemperature, tt.want) {
				t.Errorf("DefaultTemperature = %v, want %v", formatFloatPtr(spec.DefaultTemperature), formatFloatPtr(tt.want))
			}
		})
	}
}

func TestLookupModelSpecUnknownModelReturnsNotOK(t *testing.T) {
	if spec, ok := LookupModelSpec("openrouter", "vendor/unknown-model-9001"); ok {
		t.Fatalf("expected !ok for unknown model, got spec=%+v", spec)
	}
	if spec, ok := LookupModelSpec("openai", ""); ok {
		t.Fatalf("expected !ok for empty model, got spec=%+v", spec)
	}
}

func TestModelManagerSpecFetchesModelsDevReasoningMetadata(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"anthropic":{"api":null,"models":{"claude-custom":{"id":"claude-custom","reasoning":true,"reasoning_options":[{"type":"effort","values":["low","medium","high","max"]},{"type":"budget_tokens","min":1024}],"limit":{"context":200000,"output":64000}}}}}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{Provider: "anthropic", Model: "claude-custom"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	deadline := time.Now().Add(2 * time.Second)
	for {
		spec := mgr.Spec()
		if spec.ContextWindow == 200_000 && spec.MaxOutput == 64_000 && spec.Reasoning != nil {
			if !spec.Reasoning.Supported || spec.Reasoning.Mode != "effort" || !spec.Reasoning.CanDisable || len(spec.Reasoning.Efforts) != 4 || spec.Reasoning.BudgetTokensMin != 1024 {
				t.Fatalf("reasoning spec = %+v", spec.Reasoning)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Spec() = %+v, want models.dev metadata", spec)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("models.dev requests = %d, want 1", got)
	}
}

func TestDeepSeekSpecFetchesModelsDevMetadata(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"deepseek":{"api":"https://api.deepseek.com","models":{"deepseek-custom":{"reasoning":true,"reasoning_options":[{"type":"effort","values":["none","low","high","max"]}],"limit":{"context":1000000,"output":393216}}}}}`)
	}))
	defer server.Close()

	// Use an unregistered model so the normal Spec path must pass the provider
	// discovery gate rather than returning complete built-in Flash metadata.
	mgr := NewModelManager(ModelConfig{Provider: "deepseek", Model: "deepseek-custom"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	spec := waitForModelSpec(t, mgr, model.ModelSpec{ContextWindow: 1_000_000, MaxOutput: 393_216})
	if spec.Reasoning == nil || !spec.Reasoning.Supported || spec.Reasoning.Mode != "effort" || !spec.Reasoning.CanDisable ||
		strings.Join(spec.Reasoning.Efforts, ",") != "none,low,high,max" {
		t.Fatalf("reasoning = %+v, want models.dev effort metadata", spec.Reasoning)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("models.dev requests = %d, want 1", got)
	}
}

func TestModelManagerSpecPreservesModelsDevReasoningFalse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"openai":{"models":{"custom-chat":{"reasoning":false,"limit":{"context":128000,"output":4096}}}}}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{Provider: "openai", Model: "custom-chat"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	deadline := time.Now().Add(2 * time.Second)
	for {
		spec := mgr.Spec()
		if spec.Reasoning != nil {
			if spec.Reasoning.Supported {
				t.Fatalf("reasoning = %+v, want explicit unsupported", spec.Reasoning)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("models.dev reasoning=false metadata did not load")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestModelsDevCatalogCachedAcrossManagers(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"anthropic":{"models":{"claude-a":{"limit":{"context":1000,"output":100},"cost":{"input":1,"output":2}},"claude-b":{"limit":{"context":2000,"output":200}}}}}`)
	}))
	defer server.Close()

	pricing := NewModelManager(ModelConfig{Provider: "anthropic", Model: "claude-a"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	pricing.prefetchModelsDevPricing()
	for _, modelName := range []string{"claude-a", "claude-b"} {
		mgr := NewModelManager(ModelConfig{Provider: "anthropic", Model: modelName}, ProxyConfig{},
			WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
		if _, err := mgr.fetchModelsDevModelSpec(context.Background()); err != nil {
			t.Fatalf("fetchModelsDevModelSpec(%s): %v", modelName, err)
		}
	}
	if _, ok := modelsDevPriceKeyForConfig(pricing.config).estimate(pricing.cachedModelsDevCatalog(), 10, 0, 0, 5, false); !ok {
		t.Fatal("the catalog used for capability discovery did not supply a price")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("models.dev requests = %d, want one catalog fetch shared across managers", got)
	}
}

func TestModelsDevCatalogRetriesAfterFailure(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"openai":{"models":{"test-model":{"cost":{"input":1,"output":2}}}}}`)
	}))
	defer server.Close()
	t.Cleanup(func() { modelsDevCatalogCache.Delete(server.URL) })

	manager := NewModelManager(ModelConfig{Provider: "openai", Model: "test-model"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	manager.cachedModelsDevCatalog()
	current, ok := modelsDevCatalogCache.Load(server.URL)
	if !ok {
		t.Fatal("pricing lookup did not start the initial load")
	}
	failed := current.(*modelsDevCatalogCacheEntry)
	select {
	case <-failed.ready:
		if failed.err == nil {
			t.Fatal("initial load should fail")
		}
	case <-ctx.Done():
		t.Fatalf("waiting for failed load: %v", ctx.Err())
	}
	if !failed.retryAt.After(time.Now()) {
		t.Fatal("failed load did not enter backoff")
	}
	for range 5 {
		if manager.cachedModelsDevCatalog() != nil {
			t.Fatal("pricing lookup returned a catalog after a failed load")
		}
	}
	if current, _ := modelsDevCatalogCache.Load(server.URL); current != failed || requests.Load() != 1 {
		t.Fatal("pricing lookup retried during backoff")
	}

	// Expire the backoff without waiting on a real-time timer.
	expired := *failed
	expired.retryAt = time.Now().Add(-time.Second)
	modelsDevCatalogCache.Store(server.URL, &expired)
	manager.cachedModelsDevCatalog()
	if current, _ := modelsDevCatalogCache.Load(server.URL); current == &expired {
		t.Fatal("pricing lookup did not retry after backoff")
	}
	if _, err := manager.loadModelsDevCatalog(ctx, server.URL); err != nil {
		t.Fatalf("load after backoff: %v", err)
	}
	if _, ok := modelsDevPriceKeyForConfig(manager.config).estimate(manager.cachedModelsDevCatalog(), 10, 0, 0, 5, false); !ok {
		t.Fatal("successful retry did not make prices available")
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("models.dev requests = %d, want one initial request and one shared retry", got)
	}
}

func TestModelsDevCatalogReportsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", maxModelsDevCatalogBytes+1))
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{Provider: "anthropic", Model: "claude-test"}, ProxyConfig{},
		WithModelsDevURL(server.URL), WithProviderMetadataHTTPClient(server.Client()))
	_, err := mgr.fetchModelsDevModelSpec(context.Background())
	if err == nil || !strings.Contains(err.Error(), "catalog exceeds") {
		t.Fatalf("fetchModelsDevModelSpec() error = %v, want explicit oversized catalog error", err)
	}
}

func TestModelManagerSpecUsesConfig(t *testing.T) {
	mgr := NewModelManager(ModelConfig{Provider: "openrouter", Model: "google/gemini-3.5-flash"}, ProxyConfig{})
	if got := mgr.Spec().ContextWindow; got != 1_048_576 {
		t.Errorf("ModelManager.Spec().ContextWindow = %d, want 1_048_576", got)
	}

	unknown := NewModelManager(ModelConfig{Provider: "openrouter", Model: "vendor/no-such-model"}, ProxyConfig{})
	if got := unknown.Spec().ContextWindow; got != 0 {
		t.Errorf("unknown model: ContextWindow = %d, want 0 (caller falls back to yaml default)", got)
	}
}

func TestGeminiReasoningCapabilitiesMatchInteractionsThinkingLevels(t *testing.T) {
	tests := []struct {
		model   string
		efforts string
	}{
		{model: "gemini-3.8-flash", efforts: "low,medium,high"},
		{model: "gemini-3.6-flash", efforts: "minimal,low,medium,high"},
		{model: "gemini-2.5-pro", efforts: "low,medium,high"},
	}
	for _, tt := range tests {
		spec, ok := LookupModelSpec("gemini", tt.model)
		if !ok || spec.Reasoning == nil {
			t.Fatalf("LookupModelSpec(%q) = %#v, %v", tt.model, spec, ok)
		}
		if got := strings.Join(spec.Reasoning.Efforts, ","); got != tt.efforts {
			t.Errorf("%s efforts = %q, want %q", tt.model, got, tt.efforts)
		}
		if spec.Reasoning.CanDisable {
			t.Errorf("%s exposes disabled thinking, which native Interactions does not support", tt.model)
		}
	}
}

func TestModelManagerSpecUsesExplicitConfigOverrides(t *testing.T) {
	mgr := NewModelManager(ModelConfig{
		Provider:             "openrouter",
		Model:                "google/gemini-3.5-flash",
		ContextWindow:        64_000,
		ModelMaxOutputTokens: 4_096,
	}, ProxyConfig{})

	spec := mgr.Spec()
	if spec.ContextWindow != 64_000 {
		t.Errorf("ContextWindow = %d, want 64_000", spec.ContextWindow)
	}
	if spec.MaxOutput != 4_096 {
		t.Errorf("MaxOutput = %d, want 4_096", spec.MaxOutput)
	}
}

func TestModelManagerSpecAllowsPartialExplicitConfigOverrides(t *testing.T) {
	mgr := NewModelManager(ModelConfig{
		Provider:      "openrouter",
		Model:         "google/gemini-3.5-flash",
		ContextWindow: 64_000,
	}, ProxyConfig{})

	spec := mgr.Spec()
	if spec.ContextWindow != 64_000 {
		t.Errorf("ContextWindow = %d, want 64_000", spec.ContextWindow)
	}
	if spec.MaxOutput != 65_536 {
		t.Errorf("MaxOutput = %d, want registry value 65_536", spec.MaxOutput)
	}
}

func TestModelManagerSpecUsesRegistryBeforeProviderMetadata(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()

	cachePath := filepath.Join(t.TempDir(), "provider_model_metadata.json")
	cfg := ModelConfig{
		Provider: "openrouter",
		Model:    "google/gemini-3.5-flash",
		BaseURL:  server.URL + "/api/v1",
		APIKey:   "test-token",
	}
	cacheWriter := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))
	if err := cacheWriter.writeProviderModelSpecCache(model.ModelSpec{ContextWindow: 524_288, MaxOutput: 16_384}); err != nil {
		t.Fatalf("writeProviderModelSpecCache: %v", err)
	}

	mgr := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))

	spec := mgr.Spec()
	if spec.ContextWindow != 1_048_576 {
		t.Fatalf("Spec().ContextWindow = %d, want registry value 1_048_576", spec.ContextWindow)
	}
	if spec.MaxOutput != 65_536 {
		t.Fatalf("Spec().MaxOutput = %d, want registry value 65_536", spec.MaxOutput)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("requests = %d, want 0", got)
	}
}

func TestModelManagerSpecFetchesOpenRouterContextWindowWhenRegistryUnknown(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.URL.Path != "/api/v1/models" {
			t.Errorf("path = %s, want /api/v1/models", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{"id": "other/model", "context_length": 1024},
				{
					"id": "vendor/new-model",
					"context_length": 1000000,
					"top_provider": {
						"context_length": 524288,
						"max_completion_tokens": 16384
					}
				}
			]
		}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider: "openrouter",
		Model:    "vendor/new-model",
		BaseURL:  server.URL + "/api/v1",
		APIKey:   "test-token",
	}, ProxyConfig{})

	for i := 0; i < 2; i++ {
		waitForModelSpec(t, mgr, model.ModelSpec{ContextWindow: 524_288, MaxOutput: 16_384})
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 cached request", got)
	}
}

func TestModelManagerPrefetchesProviderMetadataWithoutBlockingSpec(t *testing.T) {
	var requests atomic.Int64
	requestStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	var closeStarted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if closeStarted.CompareAndSwap(false, true) {
			close(requestStarted)
		}
		<-releaseResponse
		http.Error(w, "provider unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider: "openrouter",
		Model:    "vendor/slow-model",
		BaseURL:  server.URL + "/api/v1",
		APIKey:   "test-token",
	}, ProxyConfig{})
	mgr.prefetchProviderModelSpecIfNeeded()

	select {
	case <-requestStarted:
	case <-time.After(500 * time.Millisecond):
		close(releaseResponse)
		t.Fatal("provider metadata request was not prefetched")
	}

	startedAt := time.Now()
	spec := mgr.Spec()
	if elapsed := time.Since(startedAt); elapsed > 100*time.Millisecond {
		close(releaseResponse)
		t.Fatalf("Spec() blocked for %v waiting on provider metadata", elapsed)
	}
	if spec.ContextWindow != 0 || spec.MaxOutput != 0 {
		close(releaseResponse)
		t.Fatalf("Spec() = %+v, want zero while provider metadata is pending", spec)
	}

	close(releaseResponse)
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestNewRuntimePrefetchesProviderMetadataBeforeFirstRun(t *testing.T) {
	var requests atomic.Int64
	requestStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	var closeStarted atomic.Bool
	var released atomic.Bool
	release := func() {
		if released.CompareAndSwap(false, true) {
			close(releaseResponse)
		}
	}
	defer release()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.URL.Path != "/api/v1/models" {
			t.Errorf("path = %s, want /api/v1/models", r.URL.Path)
		}
		if closeStarted.CompareAndSwap(false, true) {
			close(requestStarted)
		}
		<-releaseResponse
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer server.Close()

	rt, err := NewRuntime(Config{
		Model: ModelConfig{
			Provider: "openrouter",
			Model:    "vendor/runtime-prefetch-model",
			BaseURL:  server.URL + "/api/v1",
			APIKey:   "test-token",
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	defer rt.Close()

	select {
	case <-requestStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("provider metadata request was not prefetched during runtime initialization")
	}

	release()
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestModelManagerSpecReadsProviderMetadataFromFileCache(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "vendor/cached-model",
					"context_length": 262144,
					"top_provider": {
						"context_length": 131072,
						"max_completion_tokens": 4096
					}
				}
			]
		}`)
	}))
	defer server.Close()

	cachePath := filepath.Join(t.TempDir(), "provider_model_metadata.json")
	cfg := ModelConfig{
		Provider: "openrouter",
		Model:    "vendor/cached-model",
		BaseURL:  server.URL + "/api/v1",
		APIKey:   "test-token",
	}

	first := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))
	waitForModelSpec(t, first, model.ModelSpec{ContextWindow: 131_072, MaxOutput: 4_096})

	second := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))
	if spec := second.Spec(); spec.ContextWindow != 131_072 || spec.MaxOutput != 4_096 {
		t.Fatalf("second Spec() = %+v, want cached provider metadata", spec)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}

	data, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("ReadFile(cache): %v", err)
	}
	if strings.Contains(string(data), "test-token") {
		t.Fatalf("cache file leaked API key: %s", string(data))
	}
}

func TestWorkerFirstTurnUsesProviderMetadata(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected metadata fetch", http.StatusInternalServerError)
	}))
	defer server.Close()

	cfg := ModelConfig{Provider: "openrouter", Model: "vendor/first", BaseURL: server.URL}
	root := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(filepath.Join(t.TempDir(), "metadata.json")))
	root.SetSessionIDProvider(func() string { return "foreground" })
	rt := &Runtime{config: Config{ConfigDir: t.TempDir(), Model: cfg}, models: root, memories: NewMemoryManager(""), skills: NewSkillManager(NewSkillIndex())}
	first := model.ModelSpec{ContextWindow: 1_048_576, MaxOutput: 65_536}
	if err := root.writeProviderModelSpecCache(first); err != nil {
		t.Fatal(err)
	}
	check := func(id string, want model.ModelSpec) *Runtime {
		t.Helper()
		worker, err := rt.newWorkerExecution(id)
		if err != nil {
			t.Fatal(err)
		}
		if got := worker.effectiveContextWindow(); got != want.ContextWindow {
			t.Fatalf("%s: first context window = %d, want %d", id, got, want.ContextWindow)
		}
		if got := worker.models.Spec().MaxOutput; got != want.MaxOutput {
			t.Fatalf("%s: max output = %d, want %d", id, got, want.MaxOutput)
		}
		if root.bindings().CurrentSessionID() != "foreground" {
			t.Fatal("worker replaced foreground session binding")
		}
		return worker
	}
	worker := check("from-disk", first)

	// The active generation may have resolved metadata even if no file was written.
	cfg.Model = "vendor/second"
	second := model.ModelSpec{ContextWindow: 262_144, MaxOutput: 8_192}
	next := root.replacementFor(cfg, rt.config.ConfigDir)
	next.storeProviderModelSpec(second)
	root.replacement.Store(next)
	check("old-snapshot-during-reload", first)
	rt.config.Model = cfg
	check("after-reload", second)
	if got := worker.effectiveContextWindow(); got != first.ContextWindow {
		t.Fatalf("existing worker followed reload: context window = %d", got)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("unexpected metadata fetches: %d", got)
	}
}

func TestModelManagerSpecReadsProviderMaxOutputOnlyFromFileCache(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), "provider_model_metadata.json")
	cfg := ModelConfig{
		Provider: "openrouter",
		Model:    "vendor/max-output-only-cached-model",
		BaseURL:  "http://provider.test/api/v1",
		APIKey:   "test-token",
	}

	cacheWriter := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))
	if err := cacheWriter.writeProviderModelSpecCache(model.ModelSpec{MaxOutput: 16_384}); err != nil {
		t.Fatalf("writeProviderModelSpecCache: %v", err)
	}

	mgr := NewModelManager(cfg, ProxyConfig{}, WithProviderModelMetadataCachePath(cachePath))
	if spec := mgr.Spec(); spec.ContextWindow != 0 || spec.MaxOutput != 16_384 {
		t.Fatalf("Spec() = %+v, want cached max-output-only provider metadata", spec)
	}
}

func TestModelManagerSpecFetchesProviderMaxOutputWhenContextWindowOverrideSet(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "vendor/context-override-model",
					"context_length": 262144,
					"top_provider": {
						"context_length": 131072,
						"max_completion_tokens": 16384
					}
				}
			]
		}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider:      "openrouter",
		Model:         "vendor/context-override-model",
		BaseURL:       server.URL + "/api/v1",
		APIKey:        "test-token",
		ContextWindow: 64_000,
	}, ProxyConfig{})

	spec := waitForModelSpec(t, mgr, model.ModelSpec{ContextWindow: 64_000, MaxOutput: 16_384})
	if spec.ContextWindow != 64_000 {
		t.Fatalf("Spec().ContextWindow = %d, want explicit override 64_000", spec.ContextWindow)
	}
	if spec.MaxOutput != 16_384 {
		t.Fatalf("Spec().MaxOutput = %d, want provider metadata 16_384", spec.MaxOutput)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestModelManagerNeedsProviderMetadataWhenOnlyMaxOutputMissing(t *testing.T) {
	mgr := NewModelManager(ModelConfig{
		Provider:      "openrouter",
		Model:         "vendor/context-override-model",
		ContextWindow: 64_000,
	}, ProxyConfig{})

	if !mgr.needsProviderModelMetadata() {
		t.Fatal("needsProviderModelMetadata() = false, want true when max output is still auto")
	}
}

func TestModelManagerRetriesProviderMetadataAfterFailure(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "temporary provider failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "vendor/retry-model",
					"context_length": 262144,
					"top_provider": {
						"context_length": 131072,
						"max_completion_tokens": 4096
					}
				}
			]
		}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider: "openrouter",
		Model:    "vendor/retry-model",
		BaseURL:  server.URL + "/api/v1",
		APIKey:   "test-token",
	}, ProxyConfig{})

	waitForModelSpec(t, mgr, model.ModelSpec{ContextWindow: 131_072, MaxOutput: 4_096})
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 with retry after failure", got)
	}
}

func TestModelManagerSpecFetchesOllamaContextWindowWhenAuto(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/api/show" {
			t.Errorf("path = %s, want /api/show", r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll request body: %v", err)
		}
		if !strings.Contains(string(body), `"model":"gemma4:latest"`) {
			t.Errorf("body = %s, want model name", string(body))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"model_info": {
				"gemma4.context_length": 131072
			},
			"parameters": "num_ctx 8192\nnum_predict -1"
		}`)
	}))
	defer server.Close()

	mgr := NewModelManager(ModelConfig{
		Provider: "ollama",
		Model:    "gemma4:latest",
		BaseURL:  server.URL,
	}, ProxyConfig{})

	for i := 0; i < 2; i++ {
		waitForModelSpec(t, mgr, model.ModelSpec{ContextWindow: 8_192})
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 cached request", got)
	}
}
