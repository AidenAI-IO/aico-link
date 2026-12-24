package realtimevoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"aico-agent/internal/logging"

	"github.com/google/uuid"
)

const (
	ProviderSkydive = "skydive"
	SkydiveEndpoint = "https://chatgpt.com/realtime/sd"
)

// Skydive uses the selected ChatGPT account, never a voice provider record.
// Only the Skydive engine installs this adapter, with an OAuth-only client.
type SkydiveProvider struct {
	Client *http.Client
}

func (p SkydiveProvider) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if p.Client == nil || cfg.APIKey != "" || len(cfg.Tools) != 0 {
		return nil, errors.New("Skydive requires ChatGPT OAuth and does not accept API keys or tools")
	}
	// As in Freefall, macos selects a supported key vocabulary. The session
	// context describes the actual device, which may instead be a phone.
	session := map[string]any{
		"type":    "skydive",
		"context": cfg.Instructions,
		"computer": map[string]any{
			"platform":           "macos",
			"command_extensions": []string{"hangup"},
			"reasoning_effort":   "low",
			"drawing":            map[string]any{"supported": []string{"ink"}},
			// The device executor checks the age of the last sent frame before input.
			"timing": map[string]any{"sleep_mode": "relative", "client_monotonic": true, "client_action_freshness": true},
		},
	}
	commands := skydiveCommands{start: time.Now(), seen: make(map[string]bool)}
	if cfg.ScreenVideo && !cfg.TextOutputOnly {
		commands.input = cfg.SkydiveInput
	}
	offer := liveOffer{
		client: p.Client, endpoint: SkydiveEndpoint, session: session,
		channelID: new(uint16), translate: commands.translate,
	}
	peer, err := offer.open(ctx, 0)
	if err != nil {
		return nil, err
	}
	// A reply can span several text1 commands and there is no response.done.
	// Reuse the duplex quiet window to publish one complete chat turn.
	go peer.forwardTurns("Skydive", nil)
	return skydiveSession{peer}, nil
}

type skydiveSession struct{ *livePeer }

func (s skydiveSession) SendText(ctx context.Context, text string) error {
	return s.writeJSON(ctx, map[string]string{
		"type": "input.text.append", "event_id": uuid.NewString(),
		"submission_id": uuid.NewString(), "source": "typed", "text": text,
	})
}

// input.text.append starts inference. input.accepted is only a receipt.
func (s skydiveSession) CreateResponse(ctx context.Context) error { return ctx.Err() }

// Only expose bounded, single-line diagnostics. Never log a raw signaling
// response or event: it can contain credentials, SDP or conversation data.
var skydiveSensitive = regexp.MustCompile(`(?i)authorization|bearer\s|(?:access|refresh)[_ -]?token|api[_ -]?key|password|secret|sk-[a-z0-9]|eyJ[a-z0-9_-]+\.|[a-z0-9_-]{48,}`)

func skydiveErrorDetail(data []byte) string {
	var frame struct {
		Error map[string]any `json:"error"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return ""
	}
	field := func(key string) string {
		value, _ := frame.Error[key].(string)
		value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }), " ")
		if skydiveSensitive.MatchString(value) {
			return "[redacted]"
		}
		if r := []rune(value); len(r) > 200 {
			return string(r[:200]) + "..."
		}
		return value
	}
	var parts []string
	if code := field("code"); code != "" {
		parts = append(parts, code)
	}
	if param := field("param"); param != "" {
		parts = append(parts, "param="+param)
	}
	if message := field("message"); message != "" {
		parts = append(parts, message)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

type skydiveCommands struct {
	start  time.Time
	seen   map[string]bool
	input  SkydiveInput
	closed bool
}

// SkydiveInput is scoped to a single screen-sharing session. A failed
// command invalidates any partial gesture, not just the failed step.
type SkydiveInput interface {
	Execute(SkydiveCommand) error
	HeldModifiers() []string
	Reset()
}

// Only these local classifications may reach the log. Backend errors can
// contain typed text, keyboard values or complete device commands.
var (
	ErrSkydiveFrame       = errors.New("Skydive needs a fresh screen frame")
	ErrSkydiveGeometry    = errors.New("screen geometry changed during input")
	ErrSkydiveCoordinates = errors.New("invalid Skydive coordinates")
	ErrSkydiveDevice      = errors.New("device input is busy or unavailable")
)

func skydiveFailure(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSkydiveFrame):
		return "no_fresh_frame"
	case errors.Is(err, ErrSkydiveGeometry):
		return "screen_changed"
	case errors.Is(err, ErrSkydiveCoordinates):
		return "invalid_coordinates"
	case errors.Is(err, ErrSkydiveDevice):
		return "device_unavailable"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "interrupted"
	default:
		return "execution_failed"
	}
}

func logSkydiveAction(sequence int, cmd SkydiveCommand, reason string, elapsed time.Duration) {
	kind := cmd.Type
	level := logging.Info
	switch kind {
	case "computer.wait", "computer.sleep":
		level = logging.Debug
	case "computer.move", "computer.click", "computer.drag", "computer.scroll",
		"computer.press", "computer.hold", "computer.release", "computer.hotkey",
		"computer.text", "computer.ink", "computer.hangup", "computer.stop", "computer.confirm":
	default:
		kind = "unknown"
	}
	status := "succeeded"
	if reason != "" {
		level, status = logging.Warn, "failed"
	}
	fields := []logging.Field{
		{Key: "seq", Value: sequence}, {Key: "type", Value: kind},
		{Key: "status", Value: status}, {Key: "reason", Value: reason},
		{Key: "elapsed_ms", Value: elapsed.Milliseconds()},
	}
	if cmd.PointerTrace != nil {
		fields = cmd.appendPointerFields(fields)
	}
	_ = logging.LogEvent(level, "agent", "skydive", "action", fields...)
}

type SkydivePoint struct {
	X, Y json.RawMessage
}

// Parse only numeric coordinates. In particular, never copy arbitrary JSON
// from a malformed axis into the device log.
func skydiveAxis(raw json.RawMessage) (string, float64) {
	if raw == nil {
		return "cursor", 0
	}
	var n *float64
	if json.Unmarshal(raw, &n) == nil && n != nil {
		return "absolute", *n
	}
	var pos struct{ Absolute, Relative *float64 }
	if json.Unmarshal(raw, &pos) != nil || (pos.Absolute == nil) == (pos.Relative == nil) {
		return "invalid", 0
	}
	if pos.Absolute != nil {
		return "absolute", *pos.Absolute
	}
	return "relative", *pos.Relative
}

// Omitted axes retain the current cursor, unlike an explicit zero.
func (p SkydivePoint) Resolve(x, y float64) (float64, float64, error) {
	axis := func(raw json.RawMessage, current float64) (float64, error) {
		mode, value := skydiveAxis(raw)
		switch mode {
		case "absolute":
			return value, nil
		case "relative", "cursor":
			return current + value, nil
		default:
			return 0, errors.New("invalid Skydive coordinate")
		}
	}
	x, err := axis(p.X, x)
	if err != nil {
		return 0, 0, err
	}
	y, err = axis(p.Y, y)
	return x, y, err
}

type SkydiveCommand struct {
	SkydivePoint
	Type, Tool, Text, Button string
	Key, Character, Name     string
	Keys                     []string
	From, To                 *SkydivePoint
	Path                     json.RawMessage
	Count, Clicks            *int
	DX, DY                   *float64
	DeltaX                   *float64 `json:"delta_x"`
	DeltaY                   *float64 `json:"delta_y"`
	MS, Seconds, Duration    *float64
	// Local, per-command output. Never populated from a remote payload.
	PointerTrace *SkydivePointerTrace `json:"-"`
}

func (cmd SkydiveCommand) wait() time.Duration {
	ms := 250.0
	switch {
	case cmd.Duration != nil:
		ms = *cmd.Duration * 1000
	case cmd.Seconds != nil:
		ms = *cmd.Seconds * 1000
	case cmd.MS != nil:
		ms = *cmd.MS
	case cmd.Type == "computer.sleep":
		ms = 100
	}
	return time.Duration(min(max(ms, 0), 2000)) * time.Millisecond
}

// Pion delivers messages serially on the ordered channel. Acknowledge
// execution, not receipt. An invalid command cannot abort JSON decoding of
// the rest of the batch or allow dependent actions to run.
func (c *skydiveCommands) translate(peer *livePeer, data []byte) []Event {
	if c.closed {
		return nil
	}
	var frame struct {
		Type    string
		Session struct{ ID string }
		Updates []struct {
			Op        string
			CommandID string `json:"command_id"`
			Command   json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return []Event{{Kind: EventError, Error: errors.New("Skydive: invalid event")}}
	}
	switch frame.Type {
	case "session.created":
		return []Event{{Kind: EventReady, SessionID: frame.Session.ID}}
	case "session.closed":
		c.closed = true
		if c.input != nil {
			c.input.Reset()
		}
		return []Event{{Kind: EventClosed}}
	case "error":
		return []Event{{Kind: EventError, Error: fmt.Errorf("Skydive: request rejected%s", skydiveErrorDetail(data))}}
	case "computer.commands":
	default:
		return nil
	}
	var results []map[string]any
	var replies []string
	var blocked bool
	for _, update := range frame.Updates {
		id := update.CommandID
		if update.Op != "ready" || id == "" || c.seen[id] {
			continue
		}
		c.seen[id] = true
		select {
		case <-peer.done:
			return nil
		default:
		}
		var cmd SkydiveCommand
		result := map[string]any{"command_id": id, "status": "succeeded"}
		started := time.Now()
		reason := ""
		decodeErr := json.Unmarshal(update.Command, &cmd)
		switch cmd.Type {
		case "computer.move", "computer.click", "computer.drag", "computer.scroll":
			cmd.PointerTrace = &SkydivePointerTrace{}
		case "computer.hold", "computer.release":
			if cmd.Button != "" || (cmd.Key == "" && cmd.Character == "") {
				cmd.PointerTrace = &SkydivePointerTrace{}
			}
		}
		switch {
		case c.closed:
			reason = "closed"
		case decodeErr != nil:
			reason = "malformed"
		case cmd.Type == "computer.ink" && cmd.Tool == "text1" && strings.TrimSpace(cmd.Text) != "":
			replies = append(replies, cmd.Text)
		case cmd.Type == "computer.hangup" || cmd.Type == "computer.stop":
			c.closed = true
			if c.input != nil {
				c.input.Reset()
			}
		case cmd.Type == "computer.sleep" || cmd.Type == "computer.wait":
			// Bound idle polls and let shutdown interrupt a pending wait.
			select {
			case <-peer.done:
				return nil
			case <-time.After(cmd.wait()):
			}
		case blocked:
			reason = "prior_failure"
		case cmd.Type == "computer.confirm":
			reason = "confirmation_required"
		case c.input == nil:
			reason = "no_screen_control"
		default:
			reason = skydiveFailure(c.input.Execute(cmd))
		}
		if reason != "" {
			if !blocked && c.input != nil {
				c.input.Reset()
			}
			blocked = true
			result["status"], result["code"] = "failed", "execution_failed"
		}
		result["timestamp"] = time.Since(c.start).Microseconds()
		logSkydiveAction(len(c.seen), cmd, reason, time.Since(started))
		results = append(results, result)
	}
	if len(results) == 0 {
		return nil
	}
	held := []string{}
	if c.input != nil {
		held = c.input.HeldModifiers()
	}
	if err := peer.writeJSON(context.Background(), map[string]any{
		"type": "computer.command.results", "event_id": uuid.NewString(),
		"results": results, "held_modifiers": held,
	}); err != nil {
		return []Event{{Kind: EventError, Error: err}}
	}
	var events []Event
	if len(replies) != 0 {
		events = append(events, Event{Kind: EventTranscriptDelta, Role: "assistant", TextSource: "text", Text: strings.Join(replies, "\n")})
	}
	if c.closed {
		events = append(events, Event{Kind: EventClosed})
	}
	return events
}
