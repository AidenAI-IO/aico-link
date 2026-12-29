package realtimevoice

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// jsonRealtimeOutputAliases maps the newer response.output_* event names to
// the OpenAI-style names decoded by translateJSONRealtimeEvent. xAI normalizes
// them in its session translator; StepFun accepts both spellings directly.
var jsonRealtimeOutputAliases = map[string]string{
	"response.output_audio.delta":            "response.audio.delta",
	"response.output_audio_transcript.delta": "response.audio_transcript.delta",
	"response.output_audio_transcript.done":  "response.audio_transcript.done",
	"response.output_text.delta":             "response.text.delta",
}

func decodeJSONRealtimeEventType(body []byte, provider string) (string, error) {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", fmt.Errorf("%s realtime: decode event: %w", provider, err)
	}
	return envelope.Type, nil
}

// translateJSONRealtimeEvent decodes the OpenAI-style events shared by the
// StepFun and xAI adapters. Each case unmarshals only the fields its wire event
// defines so unexpected fields stay ignored. Provider-specific events remain in
// the adapters.
func translateJSONRealtimeEvent(body []byte, eventType, provider string) (Event, bool) {
	switch eventType {
	case "input_audio_buffer.speech_started":
		var event struct {
			ItemID       string `json:"item_id"`
			AudioStartMS int    `json:"audio_start_ms"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventSpeechStarted, ItemID: event.ItemID, AudioStartMS: event.AudioStartMS}, true
	case "input_audio_buffer.speech_stopped":
		var event struct {
			ItemID     string `json:"item_id"`
			AudioEndMS int    `json:"audio_end_ms"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventSpeechStopped, ItemID: event.ItemID, AudioEndMS: event.AudioEndMS}, true
	case "input_audio_buffer.committed":
		var event struct {
			ItemID         string `json:"item_id"`
			PreviousItemID string `json:"previous_item_id"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventInputCommitted, ItemID: event.ItemID, PreviousItemID: event.PreviousItemID}, true
	case "conversation.item.input_audio_transcription.delta":
		var event struct {
			Delta          string `json:"delta"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventTranscriptDelta, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "user", Text: event.Delta, TextSource: "audio"}, true
	case "conversation.item.input_audio_transcription.completed":
		var event struct {
			Transcript     string `json:"transcript"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventTranscriptFinal, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "user", Text: event.Transcript, TextSource: "audio", Final: true}, true
	case "conversation.item.input_audio_transcription.failed":
		var event struct {
			ItemID string `json:"item_id"`
			Error  struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		err := errors.New(event.Error.Message)
		if event.Error.Code != "" {
			err = fmt.Errorf("%s: %w", event.Error.Code, err)
		}
		return Event{Kind: EventTranscriptFailed, ItemID: event.ItemID, Role: "user", TextSource: "audio", Error: err}, true
	case "response.created":
		var event struct {
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventResponseStarted, ResponseID: event.Response.ID}, true
	case "response.text.delta", "response.audio_transcript.delta":
		var event struct {
			Delta          string `json:"delta"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		textSource := "audio"
		if eventType == "response.text.delta" {
			textSource = "text"
		}
		return Event{Kind: EventTranscriptDelta, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "assistant", Text: event.Delta, TextSource: textSource}, true
	case "response.audio_transcript.done":
		var event struct {
			Transcript     string `json:"transcript"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventTranscriptFinal, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), Role: "assistant", Text: event.Transcript, TextSource: "audio", Final: true}, true
	case "response.audio.delta":
		var event struct {
			Delta          string `json:"delta"`
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		pcm, err := base64.StdEncoding.DecodeString(event.Delta)
		if err != nil {
			return Event{Kind: EventError, Error: fmt.Errorf("%s realtime: decode audio delta: %w", provider, err)}, true
		}
		return Event{Kind: EventAudio, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), PCM: pcm}, true
	case "response.function_call_arguments.done":
		var event struct {
			ResponseID     string `json:"response_id"`
			ItemID         string `json:"item_id"`
			CallID         string `json:"call_id"`
			Name           string `json:"name"`
			Arguments      string `json:"arguments"`
			Sequence       uint64 `json:"sequence"`
			SequenceNumber uint64 `json:"sequence_number"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		return Event{Kind: EventToolCall, ResponseID: event.ResponseID, ItemID: event.ItemID, Sequence: normalizedSequence(event.Sequence, event.SequenceNumber), CallID: event.CallID, Name: event.Name, Arguments: event.Arguments}, true
	case "response.done":
		var event struct {
			Response struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Usage  *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
					TotalTokens  int `json:"total_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			return Event{Kind: EventError, Error: err}, true
		}
		var usage Usage
		if event.Response.Usage != nil {
			usage = Usage{InputTokens: event.Response.Usage.InputTokens, OutputTokens: event.Response.Usage.OutputTokens, TotalTokens: event.Response.Usage.TotalTokens}
		}
		return terminalResponseEvent(provider, event.Response.ID, event.Response.Status, usage), true
	case "conversation.item.truncated", "response.cancelled":
		return Event{Kind: EventInterruption, At: "assistant"}, true
	default:
		return Event{}, false
	}
}
