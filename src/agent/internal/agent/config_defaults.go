package agent

import (
	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/realtimevoice"
)

const (
	localeSimplifiedChinese = "zh-CN"
	localeEnglishUS         = "en-US"
	defaultLocale           = localeEnglishUS
	deviceInstruction       = "Use tools whenever reading or changing phone, external-device, or service state; combine multiple tools when needed. " +
		"After every visual observation or input-tool result, inspect the latest screen to verify the previous action, focus, and navigation state before continuing; do not blindly repeat the same click, gesture, or key. " +
		"When opening apps or finding contacts, settings, products, or page content on the phone, prefer system search, in-app search, or visible search fields instead of relying on repeated scrolling. " +
		"Treat requests to place phone calls as phone-automation tasks; do not claim they are impossible merely because there is no dedicated dial tool."
	defaultInstruction = "Keep the tone natural, concise, and suitable for TTS playback. " + deviceInstruction + " " +
		"Use wait_for_wakeup when the user is finished talking or asks to stop the voice interaction, for example when they say goodbye, tell you they need nothing else, ask you to stop listening or stop the service, or ask you to go idle, enter standby, sleep, or wait for the next wakeup. Treat these as conversation-control requests, not device or backend service-operation requests. Say a short farewell in the same response and call wait_for_wakeup in that turn; a spoken farewell alone does not end the session. Do not use it while the user is still engaged, and do not announce standby as though it were a device operation."
	// The user talks to one assistant, Aico. The realtime prompts describe
	// what Aico can do, never how the work is split between models.
	realtimeVoiceIdentity = "You are Aico, the voice assistant running on Aico Link hardware; the official website is https://aico.link. You talk with the user in real time, and you can see and operate the phone and other devices connected to Aico Link: read the screen, open apps, tap and type, check device state, look things up, and carry out multi-step tasks. Answer questions about what you can do from these abilities. " +
		"Reply briefly and naturally in the configured response language, in plain spoken sentences: no lists, Markdown, or technical details. "
	DefaultRealtimeClientDelegationInstructions = realtimeVoiceIdentity +
		"When the user wants to end this voice conversation, delegate ending the current session as a separate request in the same turn. No spoken response is required. This leaves ongoing work running. Distinguish ending this conversation from pausing speech, stopping a task, or ending a call on the phone. " +
		"Operate the connected device through client delegation. Delegate the requested action in the same turn, even for a single step or a request mixed with a greeting. If asked to open an app, delegate opening it, not a search for content in it. Do not deny device access or give manual instructions instead of trying. If the target is unclear, ask which one. " +
		"Also delegate screen inspection, external actions, exact time, memory, schedules, lookups and multi-step work. Include the user's constraints. Delegate corrections and explicit requests to stop ongoing work. Keep unrelated requests separate and do not resubmit unchanged work. " +
		"Submission and progress are not completion. Results arrive automatically; report only what the result confirms, including failures. Do not claim a cancellation until the work stops. If the result asks the user to act, explain what remains and what they need to do. Work has stopped. If they later want to continue, delegate a new objective that verifies the current state first. Never mention identifiers, agents, or the delegation mechanism."
	DefaultRealtimeFunctionDelegationInstructions = DefaultRealtimeClientDelegationInstructions +
		" Use the delegate function for client delegation. Describe the user's intent, including which work to stop. Acknowledge acceptance briefly, then end your reply. Do not poll or repeat the request. A function error means the request was not applied."
	defaultModelProvider    = "openrouter"
	defaultModelName        = "bytedance-seed/seed-2.0-lite"
	defaultModelTemperature = 0.2
	// 0 sends no output limit, so each provider applies its model default
	// (native Anthropic, which requires max_tokens, uses the model's advertised
	// output limit instead).
	defaultModelMaxResponseTokens = 0
	// minReasoningBudgetTokens is Anthropic's documented floor for
	// thinking.budget_tokens; other budget-style APIs are at or below it.
	minReasoningBudgetTokens               = 1024
	defaultModelLogRawHTTP                 = true
	defaultModelReasoningEffort            = ""
	defaultTTSProvider                     = "ekho"
	defaultTTSVoiceID                      = ""
	defaultTTSEmotion                      = ""
	defaultTTSSpeed                        = 1.0
	defaultSTTProvider                     = "openai-whisper"
	defaultSTTModel                        = "whisper-1"
	defaultSTTLanguage                     = "zh"
	tencentASRProvider                     = "tencent-asr"
	legacyTencentProvider                  = "tencent"
	legacyTencentASRProvider               = "tencent_asr"
	defaultTencentASRRegion                = "ap-shanghai"
	defaultTencentASREngineModel           = "16k_zh"
	defaultAudioSocket                     = "/run/audio_service/audio_service.sock"
	defaultAudioSampleRate                 = 16000
	defaultAudioChannels                   = 1
	defaultAudioBitWidth                   = 16
	defaultAudioArchiveStoragePath         = "/userdata/audio"
	defaultAudioArchiveMaxFiles            = 500
	defaultAudioArchiveMaxSizeMB           = 100
	defaultLLMHTTPLogRetentionDays         = 7
	defaultLogLevel                        = "info"
	defaultNotificationMemoryRetentionDays = 14
	defaultStorageMountPoint               = "/mnt/sdcard"
	defaultStorageDevice                   = "auto"
	defaultStorageMinCardFreeMB            = 64
	// Migration watermarks: start when eMMC free space drops below 10%,
	// stop once it is back at or above 50%.
	defaultStorageMigrateStartFreePct = 10
	defaultStorageMigrateStopFreePct  = 50
	defaultKeyboardDevice             = "/dev/hidg0"
	defaultMouseDevice                = "/dev/hidg1"
	defaultAndroidKeyboardDevice      = "/dev/hidg2"
	defaultFrameServiceSocket         = "/run/frame_service/frame_service.sock"
	defaultPointerMode                = "touchpad"
	defaultDeviceType                 = "iOS"
	defaultInputBackend               = "hid"
	// Prefer Realtime, but leave Config.InputMode unset until the user chooses
	// a mode. InputModeOrDefault only enables voice with configured providers.
	defaultInputMode               = "realtime"
	defaultSilenceMs               = 550
	defaultMinSpeechMs             = 300
	defaultVoiceFollowupTimeoutMs  = 5000
	defaultVoiceFirstTurnTimeoutMs = 10000
	defaultVoiceMaxTurns           = 0
	defaultMaxIterations           = -1
	defaultVoiceModelProvider      = realtimevoice.ProviderQwen
	defaultVoiceModelModel         = realtimevoice.DefaultQwenLiveModel
	defaultVoiceModelVoice         = realtimevoice.DefaultQwenLiveVoice
	// defaultContextCompactionThreshold is the fraction of the usable model
	// input budget at which conversation compaction summarizes the transcript.
	defaultContextCompactionThreshold = 0.8
	// defaultContextPruneThreshold is the fraction of the usable model input
	// budget at which deterministic pruning of stale state and older tool
	// exchanges runs. It sits below the compaction threshold so the cheap
	// deterministic pass gets a chance to free tokens before the LLM summary.
	defaultContextPruneThreshold = 0.5
	// defaultContextPruneStateLimit also triggers that cleanup once the
	// context holds more <state> messages with a screenshot. The token trigger
	// cannot catch screenshot growth: a screenshot is a few hundred tokens but
	// 50-100 KB of base64 resent in every request, so on a 145 MB board the
	// request outgrew memory long before the token trigger (about 293k tokens
	// for deepseek-flash) fired. 6 kept board latency and swap at the level of
	// 4 while pruning a third less often.
	defaultContextPruneStateLimit = 6
	// GPIO 3 (physical pin 38) is the Quick Capture button on Luckfox Pico Zero.
	// Zero disables the trigger; see QuickCaptureConfig.Validate.
	defaultQuickCaptureGPIOPin = 3

	defaultTelemetryProvider    = "langfuse"
	defaultTelemetryTimeoutSec  = 30
	defaultTelemetryMaxRetry    = 2
	defaultTelemetryEnvironment = "default"
)

func defaultBoolPtr(value bool) *bool {
	v := value
	return &v
}

// DefaultConfig returns the built-in configuration that runtime loading starts
// from before applying agent.toml. Values set in the file override these defaults.
func DefaultConfig() Config {
	return Config{
		Timezone: defaultTimezone,
		Model: ModelConfig{
			Provider: defaultModelProvider,
			Model:    defaultModelName,
			// Temperature is intentionally left unset here; the effective value is
			// resolved at load time (see applyModelTemperatureDefault). Native
			// Gemini models without a known default stay unset; other models fall
			// back to defaultModelTemperature.
			MaxResponseTokens: defaultModelMaxResponseTokens,
			LogRawHTTP:        defaultModelLogRawHTTP,
			ReasoningEffort:   defaultModelReasoningEffort,
		},
		TTS: TTSConfig{
			Provider: defaultTTSProvider,
			VoiceID:  defaultTTSVoiceID,
			Emotion:  defaultTTSEmotion,
			Speed:    defaultTTSSpeed,
		},
		STT: STTConfig{
			Provider: defaultSTTProvider,
			Model:    defaultSTTModel,
			Language: defaultSTTLanguage,
		},
		Audio: AudioConfig{
			MicSensitivity: micSensitivityLow,
			Socket:         defaultAudioSocket,
			SampleRate:     defaultAudioSampleRate,
			Channels:       defaultAudioChannels,
			BitWidth:       defaultAudioBitWidth,
			Backend:        AudioBackendAuto,
		},
		VoiceModel: VoiceModelConfig{
			Provider:          defaultVoiceModelProvider,
			Model:             defaultVoiceModelModel,
			Voice:             defaultVoiceModelVoice,
			InputAudioFormat:  "pcm",
			OutputAudioFormat: "pcm",
		},
		AudioArchive: AudioArchiveConfig{
			Enabled:     true,
			MaxFiles:    defaultAudioArchiveMaxFiles,
			MaxSizeMB:   defaultAudioArchiveMaxSizeMB,
			StoragePath: defaultAudioArchiveStoragePath,
		},
		FrameService: FrameServiceConfig{
			KeepStreamOn: false,
		},
		QuickCapture: QuickCaptureConfig{
			Enabled:         defaultBoolPtr(true),
			GPIOPin:         defaultQuickCaptureGPIOPin,
			ScreenMemoryTTL: DefaultScreenMemoryTTL,
		},
		VoiceNotifications: VoiceNotificationsConfig{
			Enabled:       defaultBoolPtr(true),
			MaxPending:    8,
			RetentionDays: defaultNotificationMemoryRetentionDays,
			ResponseTail: VoiceNotificationResponseTailConfig{
				Enabled:      defaultBoolPtr(true),
				MaxItems:     1,
				MaxTextChars: 40,
			},
			Expiration: VoiceNotificationExpirationConfig{
				DefaultTTLSeconds: 0,
				CodeTTLSeconds: map[string]int{
					"storage": 900,
				},
			},
		},
		Storage: StorageConfig{
			MountPoint:           defaultStorageMountPoint,
			Device:               defaultStorageDevice,
			MinCardFreeMB:        defaultStorageMinCardFreeMB,
			MigrateStartFreePct:  defaultStorageMigrateStartFreePct,
			MigrateStopFreePct:   defaultStorageMigrateStopFreePct,
			MonitorEnabled:       true,
			RootPath:             "/userdata",
			CheckIntervalSeconds: 300,
			WarningThresholdMB:   50,
			CriticalThresholdMB:  10,
			EmergencyThresholdMB: 5,
			RecoveryHysteresisMB: 5,
			DegradedMode: StorageDegradedModeConfig{
				DisableLLMHTTPLog:     true,
				DisableAudioArchive:   true,
				DisableSessionArchive: true,
				MaxAgentLogMB:         1,
			},
			Cleanup: StorageCleanupConfig{
				Enabled:                          true,
				LLMHTTPLogRetentionDays:          []int{7, 3, 1, 0},
				AudioArchiveRetentionDays:        []int{30, 7, 0},
				SessionArchiveRetentionDays:      []int{30},
				NotificationContextRetentionDays: []int{14, 7, 1, 0},
				CleanupRetryIntervalSeconds:      60,
			},
		},
		Log: LogConfig{
			LLMHTTPRetentionDays: defaultLLMHTTPLogRetentionDays,
			Level:                defaultLogLevel,
		},
		HID: HIDConfig{
			KeyboardDevice:        defaultKeyboardDevice,
			KeyboardLayout:        mnk.DefaultKeyboardLayout,
			MouseDevice:           defaultMouseDevice,
			AndroidKeyboardDevice: defaultAndroidKeyboardDevice,
			FrameSocket:           defaultFrameServiceSocket,
			PointerMode:           defaultPointerMode,
			InputBackend:          defaultInputBackend,
		},
		Device: DeviceConfig{
			DeviceType: defaultDeviceType,
		},
		Search: SearchConfig{
			Provider: searchProviderDuckDuckGo,
		},
		Telemetry: TelemetryConfig{
			Enabled:           defaultBoolPtr(false),
			Provider:          defaultTelemetryProvider,
			UploadScreenshots: defaultBoolPtr(true),
			UploadTimeoutSec:  defaultTelemetryTimeoutSec,
			MaxRetry:          defaultTelemetryMaxRetry,
			Tags:              []string{},
			Environment:       defaultTelemetryEnvironment,
		},
		Locale:                     defaultLocale,
		Instruction:                defaultInstruction,
		VADBackend:                 defaultVADBackend,
		VADModelPath:               defaultVADModelPath,
		VADHelperPath:              defaultVADHelperPath,
		VADSpeechThreshold:         defaultVADSpeechThreshold,
		SilenceMs:                  defaultSilenceMs,
		MinSpeechMs:                defaultMinSpeechMs,
		VoiceFollowupEnabled:       defaultBoolPtr(true),
		VoiceFollowupTimeoutMs:     defaultVoiceFollowupTimeoutMs,
		VoiceFirstTurnTimeoutMs:    defaultVoiceFirstTurnTimeoutMs,
		VoiceMaxTurns:              defaultVoiceMaxTurns,
		VoiceInterruptOnWakeup:     defaultBoolPtr(true),
		VoiceSpeakerGateEnabled:    defaultBoolPtr(false),
		VoiceSpeakerThreshold:      defaultSpeakerThreshold,
		VoiceSpeakerToolsDir:       defaultSpeakerToolsDir,
		VoiceSpeakerModelDir:       defaultSpeakerModelDir,
		VoiceSpeakerStoreDir:       defaultSpeakerStoreDir,
		VoiceSpeakerMaxProfiles:    defaultSpeakerMaxProfiles,
		TapWakeupEnabled:           defaultBoolPtr(true),
		KeywordWakeupEnabled:       defaultBoolPtr(true),
		MCPEnabled:                 defaultBoolPtr(true),
		UIGroundingEnabled:         defaultBoolPtr(true),
		MCPShellEnabled:            defaultBoolPtr(false),
		VoiceStreamingTTSEnabled:   defaultBoolPtr(true),
		VoiceToolCallSpeech:        defaultBoolPtr(true),
		VoiceProgressSpeechEnabled: defaultBoolPtr(true),
		MaxIterations:              defaultMaxIterations,
		TerminationPolicy:          DefaultTerminationPolicyConfig(),
		ContextCompactionThreshold: defaultContextCompactionThreshold,
		ContextPruneThreshold:      defaultContextPruneThreshold,
		ContextPruneStateLimit:     defaultContextPruneStateLimit,
		ScreenStableTimeoutMs:      defaultStableWaitTimeoutMs,
		ScreenStableMs:             defaultStableDurationMs,
		ScreenStableDiffThreshold:  defaultDiffThreshold,
	}
}
