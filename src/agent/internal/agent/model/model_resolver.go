package model

import (
	"strings"

	"github.com/tmc/langchaingo/chains"
	"github.com/tmc/langchaingo/llms"
)

type Model interface {
	llms.Model
	CallOptions() []chains.ChainCallOption
	Spec() ModelSpec
}

// IsOutputTruncatedStopReason reports whether a finish reason means the
// model hit its output ceiling. OpenAI-compatible APIs report "length",
// Anthropic reports "max_tokens", and the Responses API reports "incomplete".
func IsOutputTruncatedStopReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens", "max_output_tokens", "incomplete":
		return true
	default:
		return false
	}
}
