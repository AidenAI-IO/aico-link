package realtimevoice

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sync"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"
)

// The read loop owns the session metadata. Audio capture, clock fill and task
// updates can write concurrently. Keep only counters, never the media or text.
type qwenDiagnostics struct {
	start             time.Time
	upgradeID         string
	sessionID         string
	instructionTokens int
	usage             qwenUsage
	usageAt           time.Time
	contextRatio      float64
	contextAt         time.Time
	lastReport        time.Time

	mu      sync.Mutex
	seconds [60]struct {
		second int64
		qwenTraffic
	}
}

type qwenTraffic struct {
	audioFrames, inputBytes, outputBytes    int
	items, progress, commentary, textTokens int
}

func (t *qwenTraffic) add(v qwenTraffic) {
	t.audioFrames += v.audioFrames
	t.inputBytes += v.inputBytes
	t.outputBytes += v.outputBytes
	t.items += v.items
	t.progress += v.progress
	t.commentary += v.commentary
	t.textTokens += v.textTokens
}

func (d *qwenDiagnostics) record(delta qwenTraffic) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sec := int64(time.Since(d.start) / time.Second)
	b := &d.seconds[sec%int64(len(d.seconds))]
	if b.second != sec {
		b.second, b.qwenTraffic = sec, qwenTraffic{}
	}
	b.add(delta)
}

// Current second and the preceding 59 seconds, scoped to this connection.
func (d *qwenDiagnostics) recent() (total qwenTraffic) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sec := int64(time.Since(d.start) / time.Second)
	for _, b := range d.seconds {
		if sec-b.second < int64(len(d.seconds)) {
			total.add(b.qwenTraffic)
		}
	}
	return total
}

type qwenUsage struct {
	Seconds *float64 `json:"seconds"`
	Active  *float64 `json:"active_seconds"`
	Paused  *float64 `json:"paused_seconds"`
	// Keep token counts only if supplied. Never derive these from
	// duration or context occupancy.
	InputTokens  *float64 `json:"input_tokens"`
	OutputTokens *float64 `json:"output_tokens"`
	TotalTokens  *float64 `json:"total_tokens"`
}

// Usage is a cumulative snapshot. Missing fields (e.g. paused time on 3.1)
// must remain distinguishable from zero. Diagnostics never reject a frame.
func (s *qwenSession) observeUsage(body []byte, final bool) {
	d := &s.diagnostics
	var snapshot struct {
		Usage   *qwenUsage `json:"usage"`
		Context struct {
			Ratio *float64 `json:"usage_ratio"`
		} `json:"context_window"`
	}
	if json.Unmarshal(body, &snapshot) != nil {
		return
	}
	// The closing usage can omit the context measurement. Keep its own
	// timestamp so a previous ratio never looks like a fresh reading.
	now := time.Now()
	if snapshot.Context.Ratio != nil {
		d.contextRatio, d.contextAt = *snapshot.Context.Ratio, now
	}
	if snapshot.Usage == nil || *snapshot.Usage == (qwenUsage{}) {
		return
	}
	d.usage, d.usageAt = *snapshot.Usage, now
	// The server normally sends a snapshot every five seconds. Keep a
	// baseline for comparison without writing each update to flash.
	if !final && d.usageAt.Sub(d.lastReport) >= time.Minute {
		d.lastReport = d.usageAt
		s.logDiagnostics("qwen_live_usage", logging.Info)
	}
}

func (s *qwenSession) logDiagnostics(event string, level logging.Level, extra ...logging.Field) {
	d := &s.diagnostics
	t := d.recent()
	fields := []logging.Field{
		{Key: "service", Value: s.profile.service},
		{Key: "model", Value: qwenTag(s.profile.foreground)},
		{Key: "session_id", Value: qwenTag(d.sessionID)},
		{Key: "upgrade_id", Value: d.upgradeID},
	}
	fields = append(fields, extra...)
	if !d.start.IsZero() {
		fields = append(fields, logging.Field{Key: "elapsed_ms", Value: time.Since(d.start).Milliseconds()})
	}
	if !d.usageAt.IsZero() {
		fields = append(fields, logging.Field{Key: "usage_age_ms", Value: time.Since(d.usageAt).Milliseconds()})
		for _, v := range []struct {
			key   string
			value *float64
		}{
			{"seconds", d.usage.Seconds}, {"active_seconds", d.usage.Active},
			{"paused_seconds", d.usage.Paused},
			{"usage_input_tokens", d.usage.InputTokens}, {"usage_output_tokens", d.usage.OutputTokens},
			{"usage_total_tokens", d.usage.TotalTokens},
		} {
			if v.value != nil {
				fields = append(fields, logging.Field{Key: v.key, Value: *v.value})
			}
		}
	}
	if !d.contextAt.IsZero() {
		fields = append(fields,
			logging.Field{Key: "context_usage_ratio", Value: d.contextRatio},
			logging.Field{Key: "context_age_ms", Value: time.Since(d.contextAt).Milliseconds()},
		)
	}
	// Qwen uses mono PCM16 at 16 kHz in and 24 kHz out. A media frame
	// is not a model request. Text estimates exclude audio and framing.
	fields = append(fields,
		logging.Field{Key: "instructions_tokens_est", Value: d.instructionTokens},
		logging.Field{Key: "input_frames_60s", Value: t.audioFrames},
		logging.Field{Key: "input_audio_ms_60s", Value: t.inputBytes / 32},
		logging.Field{Key: "output_audio_ms_60s", Value: t.outputBytes / 48},
		logging.Field{Key: "text_items_60s", Value: t.items},
		logging.Field{Key: "progress_60s", Value: t.progress},
		logging.Field{Key: "commentary_60s", Value: t.commentary},
		logging.Field{Key: "sent_text_tokens_est_60s", Value: t.textTokens},
	)
	_ = logging.LogEvent(level, "agent", "realtime", event, fields...)
}

// Error messages already follow the normal session failure path. Only copy
// bounded metadata here. Never dump the response, request headers or URL.
var qwenMetadata = regexp.MustCompile(`^[a-zA-Z0-9_./:\[\]-]{1,128}$`)

func qwenTag(s string) string {
	if !qwenMetadata.MatchString(s) {
		return ""
	}
	return s
}

func qwenRequestID(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	for _, header := range []string{"X-Request-Id", "X-DashScope-Request-Id", "X-DashScope-RequestId"} {
		if id := qwenTag(resp.Header.Get(header)); id != "" {
			return id
		}
	}
	return ""
}

// A Live error has a nested error object. Upgrade rejections can also
// use the flat DashScope format. Preserve provider codes without guessing
// a quota dimension from a generic Throttling message.
func qwenErrorFields(body []byte) []logging.Field {
	var frame map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&frame) != nil {
		return nil
	}
	tag := func(v any) string {
		switch v := v.(type) {
		case string:
			return qwenTag(v)
		case json.Number:
			return qwenTag(v.String())
		}
		return ""
	}
	var fields []logging.Field
	add := func(key, value string) {
		if value != "" {
			fields = append(fields, logging.Field{Key: key, Value: value})
		}
	}
	detail, _ := frame["error"].(map[string]any)
	add("request_id", cmp.Or(tag(frame["request_id"]), tag(detail["request_id"])))
	add("event_id", tag(frame["event_id"]))
	add("client_event_id", cmp.Or(tag(detail["event_id"]), tag(frame["client_event_id"])))
	if detail == nil {
		detail = frame
	}
	for _, key := range []string{"type", "code", "status", "param", "metric", "limit", "current", "remaining", "retry_after"} {
		add("error_"+key, tag(detail[key]))
	}
	return fields
}

func logQwenUpgradeError(profile qwenLiveProfile, resp *http.Response, err error) {
	var status *providerretry.StatusError
	if !errors.As(err, &status) {
		return
	}
	fields := []logging.Field{
		{Key: "service", Value: profile.service},
		{Key: "model", Value: qwenTag(profile.foreground)},
		{Key: "upgrade_id", Value: qwenRequestID(resp)},
		{Key: "http_status", Value: status.Status},
	}
	if status.After > 0 {
		fields = append(fields, logging.Field{Key: "retry_after_ms", Value: status.After.Milliseconds()})
	}
	if resp != nil {
		for _, h := range []struct{ header, key string }{
			{"X-RateLimit-Limit-Requests", "requests_limit"},
			{"X-RateLimit-Remaining-Requests", "requests_remaining"},
			{"X-RateLimit-Limit-Tokens", "tokens_limit"},
			{"X-RateLimit-Remaining-Tokens", "tokens_remaining"},
		} {
			if value := qwenTag(resp.Header.Get(h.header)); value != "" {
				fields = append(fields, logging.Field{Key: h.key, Value: value})
			}
		}
	}
	fields = append(fields, qwenErrorFields([]byte(status.Body))...)
	_ = logging.LogEvent(logging.Error, "agent", "realtime", "qwen_live_upgrade_error", fields...)
}
