package agent

import (
	"regexp"
	"strings"

	"aico-agent/internal/agent/model"
)

// modelSpecRegistry covers the chat models referenced from this repo (overlay
// agent.toml, configuration docs, common OpenRouter routes used in dev/staging)
// plus the current mainstream multimodal + tool-calling models. Numbers reflect
// public model cards; when in doubt prefer the smaller advertised window so we
// err on the side of triggering compression earlier instead of overflowing the
// prompt. Models are keyed by their lowercase bare name; LookupModelSpec strips
// any vendor prefix, so "openai/gpt-5.4" and "gpt-5.4" share one entry.
//
// Only models that support both image input and tool/function calling are
// listed here, since those are the capabilities the agent relies on.
var modelSpecRegistry = map[string]model.ModelSpec{
	// OpenAI GPT-5.x and GPT-6.x families (vision + tool calling). ContextWindow
	// is the total advertised window; MaxOutput is reserved from it only when the
	// request sends it as the output limit (see defaultOutputReservation).
	// Astra, Sol, and GPT-5.5 Pro reject a custom temperature, so pin the API
	// default of 1 instead of letting the global fallback apply.
	"gpt-6.3-astra": {ContextWindow: 1_050_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, false)},
	"gpt-6.2-sol":   {ContextWindow: 1_050_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, false)},
	"gpt-6.1-terra": {ContextWindow: 1_050_000, MaxOutput: 128_000, Reasoning: effortReasoning([]string{"none", "low", "medium", "high", "xhigh", "max"}, true)},
	"gpt-6-luna":    {ContextWindow: 1_050_000, MaxOutput: 128_000, Reasoning: effortReasoning([]string{"none", "low", "medium", "high", "xhigh", "max"}, true)},
	"gpt-5.5":       {ContextWindow: 1_050_000, MaxOutput: 128_000, Reasoning: effortReasoning([]string{"none", "low", "medium", "high", "xhigh"}, true)},
	"gpt-5.5-pro":   {ContextWindow: 1_050_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"medium", "high", "xhigh"}, false)},
	"gpt-5.4":       {ContextWindow: 1_050_000, MaxOutput: 128_000, Reasoning: effortReasoning([]string{"none", "low", "medium", "high", "xhigh"}, true)},
	"gpt-5.4-mini":  {ContextWindow: 400_000, MaxOutput: 128_000, Reasoning: effortReasoning([]string{"none", "low", "medium", "high", "xhigh"}, true)},

	// Anthropic Claude family (vision + tool calling). Opus 4.8 and the Claude 5
	// models reject a custom temperature, so pin the API default of 1.
	"claude-fable-5-2":  {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-opus-5-6":   {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-sonnet-5-6": {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-sonnet-5-5": {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-haiku-5-5":  {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-fable-5":    {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-opus-5":     {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	"claude-opus-4-8":   {ContextWindow: 1_000_000, MaxOutput: 128_000, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, true)},
	// Sonnet 4.6 exposes adaptive effort as the primary control and retains
	// the exact budget_tokens override for callers that need a hard ceiling.
	"claude-sonnet-4-6": {ContextWindow: 1_000_000, MaxOutput: 128_000, Reasoning: effortBudgetReasoning([]string{"low", "medium", "high", "max"}, 1024, 0, true)},
	"claude-haiku-4-5":  {ContextWindow: 200_000, MaxOutput: 64_000, Reasoning: budgetReasoning(1024, 0, true)},

	// Google Gemini family (vision + tool calling). Context windows are per
	// official model cards. The effort lists mirror the thinking_level values
	// each model accepts: Gemini 4 Carbon, 3.8, 3.7, and the 2.5 models take
	// low/medium/high; Neon and Hydrogen add xhigh; 3.6, 3.5 Flash, and 3.5
	// Flash-Lite add minimal; Helium adds both. No Gemini model here can
	// disable thinking, so none set CanDisable. Pin low on Gemini 4, Helium, and
	// the current Flash models to keep voice interactions responsive.
	//
	// The Gemini 3 and newer models pin DefaultTemperature to their documented
	// default of 1.0. Google strongly recommends leaving temperature there for all Gemini 3
	// models, warning that setting it below 1.0 may cause looping or degraded
	// performance on complex reasoning and math tasks. Without this pin the
	// global defaultModelTemperature (0.2) applies, so every request would ship
	// the exact value Google advises against. The 2.5 models are deliberately
	// left unpinned: their default is per-model metadata reported by models.get
	// rather than a documented constant, and Google's migration note treats an
	// explicit low temperature on 2.5 as a legitimate prior pattern. An explicit
	// model.temperature still wins for every entry.
	"gemini-helium":         {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"minimal", "low", "medium", "high", "xhigh"}, false)},
	"gemini-4-neon":         {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh"}, false)},
	"gemini-4-hydrogen":     {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh"}, false)},
	"gemini-4-carbon":       {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},
	"gemini-3.8-flash":      {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},
	"gemini-3.7-flash":      {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},
	"gemini-3.6-flash":      {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"minimal", "low", "medium", "high"}, false)},
	"gemini-3.5-flash":      {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"minimal", "low", "medium", "high"}, false)},
	"gemini-3.5-flash-lite": {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"minimal", "low", "medium", "high"}, false)},
	"gemini-2.5-flash":      {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},
	"gemini-2.5-pro":        {ContextWindow: 1_048_576, MaxOutput: 65_536, DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},

	// Moonshot Kimi K3 (vision + tool calling). Reached via the Moonshot
	// OpenAI-compatible endpoint (bare model name) or the OpenRouter route.
	// K3 only accepts temperature=1, so pin it as the default; a user-set
	// model.temperature still overrides. K3 is forced-reasoning and defaults to
	// "max" effort, which stalls streaming for several seconds before any content
	// arrives; pin "low" as the default to keep voice interactions responsive. A
	// user-set model.reasoning_effort still overrides.
	"kimi-k3": {ContextWindow: 1_048_576, MaxOutput: 131_072, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "high", "max"}, false)},
	// K3.1 Pro and K3.2 Flash follow the same temperature and effort policy. The
	// catalog lists their output limit as the whole context window; keep K3's cap
	// because native Anthropic transports reserve MaxOutput from the input budget.
	"kimi-k3.2-flash": {ContextWindow: 1_048_576, MaxOutput: 131_072, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, false)},
	"kimi-k3.1-pro":   {ContextWindow: 1_048_576, MaxOutput: 131_072, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"low", "high", "max"}, false)},

	// ByteDance Doubao Seed 2.1 Pro on Volcengine Ark (vision + tool calling),
	// reached through Ark's OpenAI-compatible endpoint. The window and output cap
	// come from the published model directory listings (256K context / 128K
	// output); the Ark console is the authority, so set context_window and
	// model_max_output_tokens explicitly if a dated release differs. Ark supports
	// reasoning_effort minimal/low/medium/high and treats an omitted value as
	// "high", which delays the first streamed token by seconds; pin "low" so
	// voice interactions stay responsive. A user-set model.reasoning_effort still
	// overrides. Ark places no constraint on temperature, so no default is set.
	// Other dated releases need their own entry, keyed by the exact Ark model id.
	"doubao-seed-2-1-pro-260628": {ContextWindow: 262_144, MaxOutput: 131_072, DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, true)},
	// Newer Doubao releases. Seed 2.2 Turbo rejects a custom temperature. The Pro
	// 260915 efforts were verified against the live Ark API, which accepts more
	// values than models.dev lists.
	"doubao-seed-2-2-turbo-261215": {ContextWindow: 1_048_576, MaxOutput: 262_144, DefaultTemperature: floatPtr(1), DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"none", "low", "high", "max"}, true)},
	"doubao-seed-2-1-pro-260915":   {ContextWindow: 1_048_576, MaxOutput: 262_144, DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, true)},
	"doubao-seed-2-1-lite-260915":  {ContextWindow: 1_048_576, MaxOutput: 262_144, DefaultReasoningEffort: stringPtr("low"), Reasoning: effortReasoning([]string{"none", "low", "medium", "high"}, true)},

	// DeepSeek Flash supports vision and tool calling.
	// Published limits: https://api-docs.deepseek.com/quick_start/pricing
	// (2026-09-14). Use a conservative 1,000,000 tokens for the advertised 1M
	// window. Default to non-thinking mode for fast device interactions.
	"deepseek-flash": {ContextWindow: 1_000_000, MaxOutput: 393_216, DefaultReasoningEffort: stringPtr("none"), Reasoning: effortReasoning([]string{"none", "low", "high", "max"}, true)},
	// DeepSeek V4.1 Flash on OpenRouter, Volcengine Ark, and self-hosted vLLM.
	// The V4.1 chat template rejects minimal and medium with HTTP 400 and thinks
	// when reasoning_effort is omitted, so send "none" by default. The 1214
	// open-weight release also accepts xhigh.
	"deepseek-v4.1-flash-1214":   {ContextWindow: 1_048_576, MaxOutput: 393_216, DefaultReasoningEffort: stringPtr("none"), Reasoning: effortReasoning([]string{"none", "low", "high", "xhigh", "max"}, true)},
	"deepseek-v4.1-flash":        {ContextWindow: 1_048_576, MaxOutput: 393_216, DefaultReasoningEffort: stringPtr("none"), Reasoning: effortReasoning([]string{"none", "low", "high", "max"}, true)},
	"deepseek-v4-1-flash-261214": {ContextWindow: 1_048_576, MaxOutput: 393_216, DefaultReasoningEffort: stringPtr("none"), Reasoning: effortReasoning([]string{"none", "low", "high", "max"}, true)},
	// Pro is text-only. Restore alongside its display preset after verifying vision support and limits.
	// "deepseek-v4-pro": {ContextWindow: 1_000_000, MaxOutput: 393_216, DefaultReasoningEffort: stringPtr("none"), Reasoning: effortReasoning([]string{"none", "low", "high", "max"}, true)},

	// Qwen3.8-27B on OpenRouter (vision + tool calling). Context window is
	// 256K per the Qwen3 published model card. Default reasoning_effort is
	// "medium" because Qwen3.8 includes native reasoning and performs best
	// with medium-level reasoning effort out of the box.
	"qwen3.8-27b": {ContextWindow: 262_144, MaxOutput: 32_768, DefaultReasoningEffort: stringPtr("medium"), Reasoning: effortReasoning([]string{"none", "low", "medium", "high"}, true)},
	// Current Qwen flagship and Flash models.
	"qwen4-max":     {ContextWindow: 1_000_000, MaxOutput: 131_072, Reasoning: effortReasoning([]string{"none", "low", "high", "xhigh"}, true)},
	"qwen3.8-flash": {ContextWindow: 1_000_000, MaxOutput: 131_072, Reasoning: effortReasoning([]string{"none", "low", "medium", "xhigh"}, true)},

	// Other vendors' current vision + tool calling models, reached through
	// OpenRouter or an OpenAI-compatible endpoint. Limits use the smaller value
	// when the vendor and OpenRouter disagree. Grok publishes no output limit
	// separate from its window, so cap it like Kimi.
	"grok-4.7":          {ContextWindow: 500_000, MaxOutput: 131_072, Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh"}, false)},
	"glm-5.4":           {ContextWindow: 1_000_000, MaxOutput: 131_072, Reasoning: effortReasoning([]string{"low", "high", "max"}, false)},
	"glm-5.3-flash":     {ContextWindow: 1_000_000, MaxOutput: 131_072, Reasoning: effortReasoning([]string{"low", "high", "max"}, false)},
	"minimax-m4":        {ContextWindow: 1_000_000, MaxOutput: 262_144, DefaultTemperature: floatPtr(1), Reasoning: effortReasoning([]string{"low", "medium", "high", "xhigh", "max"}, false)},
	"mistral-large-4-0": {ContextWindow: 1_048_576, MaxOutput: 262_144, Reasoning: effortReasoning([]string{"low", "medium", "high"}, false)},
	"muse-ember-1.1":    {ContextWindow: 1_048_576, MaxOutput: 524_288, Reasoning: effortReasoning([]string{"minimal", "low", "medium", "high", "xhigh", "max"}, false)},

	// Existing entries retained for back-compat with dev/staging configs.
	"seed-2.0-lite": {ContextWindow: 128_000, MaxOutput: 8_192},
}

func effortReasoning(efforts []string, canDisable bool) *model.ReasoningSpec {
	return &model.ReasoningSpec{Supported: true, Mode: "effort", Efforts: efforts, CanDisable: canDisable}
}

func unsupportedReasoning() *model.ReasoningSpec {
	return &model.ReasoningSpec{Supported: false}
}

func budgetReasoning(min, max int, canDisable bool) *model.ReasoningSpec {
	return &model.ReasoningSpec{Supported: true, Mode: "budget_tokens", CanDisable: canDisable, BudgetTokensMin: min, BudgetTokensMax: max}
}

func effortBudgetReasoning(efforts []string, min, max int, canDisable bool) *model.ReasoningSpec {
	return &model.ReasoningSpec{Supported: true, Mode: "effort", Efforts: efforts, CanDisable: canDisable, BudgetTokensMin: min, BudgetTokensMax: max}
}

// floatPtr returns a pointer to v, letting map-literal ModelSpec entries set
// optional float fields like DefaultTemperature inline.
func floatPtr(v float64) *float64 {
	return &v
}

// stringPtr returns a pointer to v, letting map-literal ModelSpec entries set
// optional string fields like DefaultReasoningEffort inline.
func stringPtr(v string) *string {
	return &v
}

// boolPtr returns a pointer to v, letting request payloads set optional bool
// fields inline without temporary variables.
func boolPtr(v bool) *bool {
	return &v
}

var claudeDottedVersion = regexp.MustCompile(`-(\d+)\.(\d+)`)

func lookupModelSpecKey(key string) (model.ModelSpec, bool) {
	if spec, ok := modelSpecRegistry[key]; ok {
		return cloneModelSpec(spec), true
	}

	// Claude model IDs are also commonly written with a dotted version (for
	// example, claude-sonnet-5.5 on OpenRouter). Keep the registry canonicalized
	// on the hyphenated IDs while accepting either spelling from provider configs.
	if strings.Contains(key, "claude-") {
		if spec, ok := modelSpecRegistry[claudeDottedVersion.ReplaceAllString(key, "-$1-$2")]; ok {
			return cloneModelSpec(spec), true
		}
	}

	return model.ModelSpec{}, false
}

func cloneModelSpec(spec model.ModelSpec) model.ModelSpec {
	if spec.Reasoning != nil {
		reasoning := *spec.Reasoning
		reasoning.Efforts = append([]string(nil), spec.Reasoning.Efforts...)
		if reasoning.DefaultEffort == "" && spec.DefaultReasoningEffort != nil {
			reasoning.DefaultEffort = *spec.DefaultReasoningEffort
		}
		spec.Reasoning = &reasoning
	}
	return spec
}

// LookupModelSpec returns the spec for the given (provider, model). The model
// may carry a vendor prefix (e.g. "google/gemini-3.5-flash"), which is ignored.
// The boolean is false when the model is unknown; callers must then fall back
// to a configured default.
func LookupModelSpec(provider, modelName string) (model.ModelSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(modelName))
	key = key[strings.LastIndex(key, "/")+1:]
	spec, ok := lookupModelSpecKey(key)
	if !ok {
		return model.ModelSpec{}, false
	}
	return scopeModelSpecToProvider(provider, spec), true
}

func scopeModelSpecToProvider(provider string, spec model.ModelSpec) model.ModelSpec {
	if normalizedProviderName(provider) == CodexProvider {
		// The subscription endpoint has a smaller window than the public API.
		spec.ContextWindow = min(spec.ContextWindow, 272_000)
	}
	if spec.Reasoning == nil || strings.TrimSpace(provider) == "" || strings.EqualFold(strings.TrimSpace(provider), "anthropic") {
		return spec
	}
	if spec.Reasoning.BudgetTokensMin == 0 && spec.Reasoning.BudgetTokensMax == 0 && spec.Reasoning.Mode != "budget_tokens" {
		return spec
	}
	if len(spec.Reasoning.Efforts) == 0 {
		spec.Reasoning = unsupportedReasoning()
		return spec
	}
	reasoning := *spec.Reasoning
	reasoning.Mode = "effort"
	reasoning.BudgetTokensMin = 0
	reasoning.BudgetTokensMax = 0
	spec.Reasoning = &reasoning
	return spec
}
