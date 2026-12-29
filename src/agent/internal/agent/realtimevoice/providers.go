package realtimevoice

import "strings"

const (
	ProviderQwen       = "qwen"
	ProviderSpeko      = "speko"
	ProviderOpenAI     = "openai"
	ProviderGemini     = "gemini"
	ProviderXAI        = "xai"
	ProviderMoss       = "moss"
	ProviderVolcengine = "volcengine"
	ProviderStepFun    = "stepfun"
	ProviderOpenRouter = "openrouter"
)

type ProviderDescriptor struct {
	Name             string
	Label            string
	ModelPlaceholder string
	VoicePlaceholder string
	// A voice-only provider can still speak asynchronous task updates
	// through NotificationSender, without accepting arbitrary user text.
	VoiceOnly bool
	// ClientDelegation means native delegation events instead of the
	// delegate function. Delivery depends on the session's CommentarySender.
	ClientDelegation bool
}

var providerDescriptors = []ProviderDescriptor{
	{Name: ProviderQwen, Label: "Qwen Live", ModelPlaceholder: DefaultQwenLiveModel, VoicePlaceholder: DefaultQwenLiveVoice, ClientDelegation: true},
	{Name: ProviderSpeko, Label: "Speko S2S", VoicePlaceholder: "auto"},
	{Name: ProviderOpenAI, Label: "OpenAI GPT-Live", ModelPlaceholder: DefaultOpenAILiveModel, VoicePlaceholder: DefaultOpenAILiveVoice, ClientDelegation: true},
	{Name: ProviderGemini, Label: "Google Gemini Live", ModelPlaceholder: DefaultGeminiLiveModel, VoicePlaceholder: "Puck"},
	{Name: ProviderXAI, Label: "xAI Grok Voice", ModelPlaceholder: DefaultXAIRealtimeModel, VoicePlaceholder: "eve"},
	{Name: ProviderMoss, Label: "MOSS Live", ModelPlaceholder: DefaultMossLiveModel, VoiceOnly: true, ClientDelegation: true},
	{Name: ProviderVolcengine, Label: "Volcengine · Doubao Seed Realtime", ModelPlaceholder: DefaultSeedRealtimeModel, VoicePlaceholder: DefaultSeedRealtimeVoice, VoiceOnly: true},
	{Name: ProviderStepFun, Label: "StepFun · StepAudio Realtime", ModelPlaceholder: DefaultStepFunRealtimeModel, VoicePlaceholder: DefaultStepFunRealtimeVoice},
	{Name: ProviderOpenRouter, Label: "OpenRouter Realtime", ModelPlaceholder: DefaultOpenRouterRealtimeModel},
}

func ProviderDescriptors() []ProviderDescriptor {
	return append([]ProviderDescriptor(nil), providerDescriptors...)
}

func LookupProviderDescriptor(name string) (ProviderDescriptor, bool) {
	name = normalizeProviderName(name)
	for _, descriptor := range providerDescriptors {
		if descriptor.Name == name {
			return descriptor, true
		}
	}
	return ProviderDescriptor{}, false
}

func IsProvider(name string) bool {
	_, ok := LookupProviderDescriptor(name)
	return ok
}

func normalizeOpenRouterModelBase(model string) string {
	base := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.IndexByte(base, ':'); idx >= 0 {
		base = strings.TrimSpace(base[:idx])
	}
	return base
}

func IsOpenRouterGPTLiveModel(model string) bool {
	base := normalizeOpenRouterModelBase(model)
	return base == "openai/gpt-live-1" ||
		base == "openai/gpt-live-1.2" ||
		strings.HasPrefix(base, "openai/gpt-live-") ||
		base == "gpt-live-1" ||
		base == "gpt-live-1.2" ||
		strings.HasPrefix(base, "gpt-live-")
}

func isOpenRouterGeminiLiveModel(model string) bool {
	base := normalizeOpenRouterModelBase(model)
	return (strings.HasPrefix(base, "google/gemini-") || strings.HasPrefix(base, "gemini-")) &&
		strings.Contains(base, "live") && !strings.Contains(base, "duplex")
}

// VoiceSurvivesModelChange reports whether a saved voice still applies after a
// provider switches models. OpenRouter fronts vendors with unrelated voices;
// every other provider has one catalog. An empty model is the default.
func VoiceSurvivesModelChange(provider, from, to string) bool {
	if normalizeProviderName(provider) != ProviderOpenRouter {
		return true
	}
	base := func(model string) string {
		if model = normalizeOpenRouterModelBase(model); model == "" {
			return DefaultOpenRouterRealtimeModel
		}
		return model
	}
	return base(from) == base(to)
}

func UsesClientDelegation(provider, model string) bool {
	if normalizeProviderName(provider) == ProviderOpenRouter {
		return IsOpenRouterGPTLiveModel(model)
	}
	descriptor, _ := LookupProviderDescriptor(provider)
	return descriptor.ClientDelegation
}
