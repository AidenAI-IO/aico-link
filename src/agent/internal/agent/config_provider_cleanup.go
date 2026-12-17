package agent

import (
	"slices"
	"strings"

	"aico-agent/internal/configdoc"
)

// pruneUnknownProviders runs on persisted settings before defaults or legacy
// credentials are applied. Return the same edits for the next atomic save; a
// read (including a dry run) must never rewrite the user's file.
func pruneUnknownProviders(grouped map[string]any) []configdoc.Operation {
	var edits []configdoc.Operation
	clear := func(path []string, keys ...string) {
		table, _ := tableAt(grouped, path...)
		for _, key := range keys {
			if _, ok := table[key]; ok {
				delete(table, key)
				edits = append(edits, configdoc.Operation{Path: slices.Concat(path, []string{key}), Delete: true})
			}
		}
	}

	// Resolve names before testing bare types: a record may shadow a built-in
	// type. Never reinterpret a removed record's flat settings as another
	// provider's credentials. Leave malformed records to the normal decoder.
	prune := func(selection, records []string, implicit string, known func(string) bool, fields ...string) bool {
		section, _ := tableAt(grouped, selection...)
		ref, _ := section["provider"].(string)
		if _, declared := section["provider"]; !declared {
			// The default name may itself resolve to an obsolete record.
			ref = implicit
		}
		ref = strings.TrimSpace(ref)
		providers, _ := tableAt(grouped, records...)
		_, named := providers[ref]
		reset := ref != "" && !named && !known(ref)
		for name, value := range providers {
			record, _ := value.(map[string]any)
			kind, err := providerRecordType(record)
			if err != nil || strings.TrimSpace(kind) == "" || known(kind) {
				continue
			}
			delete(providers, name)
			edits = append(edits, configdoc.Operation{Path: slices.Concat(records, []string{name}), DeleteTable: true})
			if name == ref {
				reset = true
			}
		}
		if reset {
			clear(selection, "provider", "api_key", "model", "base_url")
			clear(selection, fields...)
		}
		return reset
	}

	prune([]string{"model_settings", "model"}, []string{"model_settings", "providers"},
		defaultModelProvider, isKnownProviderType, "api_mode", "reasoning_effort", "reasoning_budget_tokens")
	// Classic providers are opt-in, unlike the main and Realtime defaults.
	stt := prune([]string{"voice_settings", "classic", "stt"}, []string{"voice_settings", "classic", "stt", "providers"},
		"", isKnownSTTProviderType, "app_id", "secret_id", "secret_key", "region", "engine_model_type")
	tts := prune([]string{"voice_settings", "classic", "tts"}, []string{"voice_settings", "classic", "tts", "providers"},
		"", isKnownTTSProviderType, "voice_id", "emotion", "reference_id")
	realtime := prune([]string{"voice_settings", "realtime"}, []string{"voice_settings", "realtime", "providers"},
		defaultVoiceModelProvider, isKnownVoiceModelProviderType, "upstream_provider", "agent_id", "workspace_id",
		"region", "auth_mode", "project_id", "location", "endpoint", "realtime_protocol", "thinking_level", "voice",
		"turn_detection", "turn_detection_threshold", "turn_detection_silence_ms", "turn_detection_eagerness")
	mode, _ := tableAt(grouped, "voice_settings", "mode")
	input, _ := mode["input_mode"].(string)
	input = strings.ToLower(strings.TrimSpace(input))
	if (input == "stt" && (stt || tts)) || (input == "realtime" && realtime) {
		clear([]string{"voice_settings", "mode"}, "input_mode")
	}
	return edits
}
