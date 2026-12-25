package realtimevoice

const (
	ProviderQwen       = "qwen"
	ProviderSpeko      = "speko"
	ProviderOpenAI     = "openai"
	ProviderGemini     = "gemini"
	ProviderXAI        = "xai"
	ProviderMoss       = "moss"
	ProviderVolcengine = "volcengine"
	ProviderStepFun    = "stepfun"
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
