package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/eventqueue"
	"aico-agent/internal/logging"
	"aico-agent/internal/routines"
)

const (
	maxPreviewItems  = 20
	maxPreviewPoints = 96
	maxPreviewImages = 9
	// The phone downloads the whole set before it opens the viewer.
	maxPreviewImageBytes = 5 << 20
)

const resultCardRetry = 5 * time.Second

// followResultCards turns the queue's result events into conversation rows
// until another controller replaces this one. An event settles only after its
// rows are saved, so a restart in between shows them again under the same IDs.
func (s *Server) followResultCards(controller AgentTaskController, replaced <-chan struct{}) {
	source, ok := controller.(interface{ DeliveryQueue() *eventqueue.Queue })
	if !ok {
		return
	}
	queue := source.DeliveryQueue()
	if queue == nil {
		return
	}
	// SetAgentTasks takes this lock, so nothing is written after a history
	// clear detached the controller.
	attached := func(do func()) bool {
		s.agentTasks.mu.RLock()
		defer s.agentTasks.mu.RUnlock()
		select {
		case <-replaced:
			return false
		default:
			do()
			return true
		}
	}
	go func() {
		store := s.rawConversation()
		for {
			changed := queue.Subscribe()
			var shown []string
			if !attached(func() { shown = s.publishResultCards(store, queue) }) {
				return
			}
			var retry <-chan time.Time
			if len(shown) > 0 {
				err := store.flush(resultCardRetry)
				if err == nil && !attached(func() {
					for _, id := range shown {
						if err = queue.Withdraw(id); err != nil {
							return
						}
					}
				}) {
					return
				}
				if err != nil {
					logging.Warnf("agent", "conversation", "Save result cards: %v", err)
					retry = time.After(resultCardRetry)
				}
			}
			select {
			case <-replaced:
				return
			case <-changed:
			case <-retry:
			}
		}
	}()
}

// publishResultCards adds the rows that are missing and returns the events
// they came from.
func (s *Server) publishResultCards(store *conversationStore, queue *eventqueue.Queue) (shown []string) {
	for _, pending := range queue.ListPending() {
		result, ok := agenttask.DecodeResult(pending.Event)
		if !ok {
			continue
		}
		shown = append(shown, pending.ID)
		locale := liveActivityLocale(s.runtime.ConfigSnapshot().LocaleOrDefault())
		store.mu.Lock()
		for i, preview := range result.Previews {
			id := fmt.Sprintf("result:%s:%d", result.TaskID, i)
			if _, exists := store.indices[id]; exists {
				continue
			}
			card := &Card{
				CardID: id, Kind: "result", SchemaVersion: 1, TaskID: result.TaskID,
				SourceTool: preview.Source, Locale: locale,
				Title: preview.Title, Data: preview.Data, CreatedAt: result.CompletedAt,
			}
			store.publish(ConversationMessage{ID: id, Card: card, Message: Message{
				Type: "card", Source: "worker", Timestamp: result.CompletedAt, Content: preview.Title,
			}}, true)
		}
		store.mu.Unlock()
	}
	return shown
}

func makePreview(title string, data any) agenttask.Preview {
	raw, _ := json.Marshal(data)
	return agenttask.Preview{Title: title, Data: raw}
}

type previewItem struct {
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

func recordList(ctx context.Context, source, title string, items []previewItem) {
	b := agenttask.Previews(ctx)
	if len(items) == 0 {
		b.Record(source, false)
		return
	}
	b.Record(source, false, makePreview(title, map[string]any{"view": "list", "items": items}))
}

// previewSchedule writes times in the user's timezone, because clients show the
// digits as they are. Routines are stored in UTC.
func previewSchedule(ctx context.Context, rows []routines.Routine, timezone string) {
	if agenttask.Previews(ctx) == nil {
		return
	}
	pending := make([]routines.Routine, 0, len(rows))
	for _, r := range rows {
		if r.Status == "scheduled" {
			pending = append(pending, r)
		}
	}
	slices.SortStableFunc(pending, func(a, b routines.Routine) int { return a.RunAt.Compare(b.RunAt) })
	var items []previewItem
	for _, r := range pending[:min(maxPreviewItems, len(pending))] {
		items = append(items, previewItem{truncateRunes(r.Task, 120), configuredTime(r.RunAt, timezone).Format(time.RFC3339)})
	}
	recordList(ctx, "schedule", "schedule", items)
}

// userTimezone is the phone's zone when the App reported one, else the
// configured zone.
func (r *Runtime) userTimezone() string {
	if tools := r.toolSnapshot(); tools != nil {
		if timezone := tools.phoneBridge.CompanionAppFacts().TimeZone; timezone != "" {
			return timezone
		}
	}
	return r.ConfigSnapshot().TimezoneOrDefault()
}

func previewCalendar(ctx context.Context, events []map[string]any) {
	recordList(ctx, "calendar_query", "calendar", calendarItems(events))
}

func calendarItems(events []map[string]any) []previewItem {
	var items []previewItem
	for _, event := range events {
		title, _ := event["title"].(string)
		start, _ := event["start_at"].(string)
		if title == "" || start == "" {
			continue
		}
		// A bare date marks an all-day event; its midnight is not a start time.
		if allDay, _ := event["all_day"].(bool); allDay && len(start) > len(time.DateOnly) {
			start = start[:len(time.DateOnly)]
		}
		items = append(items, previewItem{truncateRunes(title, 120), truncateRunes(start, 40)})
		if len(items) == maxPreviewItems {
			break
		}
	}
	return items
}

type previewPoint struct {
	Label string  `json:"label"`
	Value float64 `json:"value"`
}

// healthSeries names the chart and the fields holding each metric's points.
var healthSeries = map[string]struct{ view, rows, label, value string }{
	"steps":              {"bar", "buckets", "start", "value"},
	"distance":           {"bar", "buckets", "start", "value"},
	"active_energy":      {"bar", "buckets", "start", "value"},
	"sleep":              {"bar", "nights", "date", "asleep_minutes"},
	"heart_rate":         {"line", "buckets", "start", "avg"},
	"resting_heart_rate": {"line", "buckets", "start", "avg"},
	"body_mass":          {"line", "samples", "at", "value"},
}

// previewPhoneData keeps only chart coordinates: raw phone replies can contain
// unrelated private fields. Location is recorded as sensitive, never shown.
func previewPhoneData(ctx context.Context, source string, data map[string]any) {
	b := agenttask.Previews(ctx)
	switch source {
	case "location_get":
		b.Record(source, true)
	case "health_query":
		b.Record(source, true, healthPreviews(data)...)
	}
}

func healthPreviews(data map[string]any) []agenttask.Preview {
	var previews []agenttask.Preview
	metrics, _ := data["metrics"].(map[string]any)
	for _, name := range healthMetrics {
		series, ok := healthSeries[name]
		metric, _ := metrics[name].(map[string]any)
		if !ok || metric == nil {
			continue
		}
		rows, _ := metric[series.rows].([]any)
		var points []previewPoint
		for _, raw := range rows {
			row, _ := raw.(map[string]any)
			label, _ := row[series.label].(string)
			value, ok := row[series.value].(float64)
			if label != "" && ok {
				points = append(points, previewPoint{truncateRunes(label, 40), value})
			}
		}
		if len(points) == 0 {
			continue
		}
		points = points[max(0, len(points)-maxPreviewPoints):]
		unit, _ := metric["unit"].(string)
		previews = append(previews, makePreview(name, map[string]any{
			"view": series.view, "unit": truncateRunes(unit, 16), "points": points,
		}))
	}
	return previews
}

type previewImage struct {
	File   sharedFile `json:"file"`
	Source string     `json:"source,omitempty"`
}

// recordFinishPreview replaces the run's file preview, or clears an earlier one
// when this finish names no file.
func recordFinishPreview(ctx context.Context, input string, takeover bool) error {
	var args struct {
		Files []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
		} `json:"preview_files"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return errors.New("preview_files must be a list of objects with a path")
	}
	b := agenttask.Previews(ctx)
	if len(args.Files) == 0 {
		b.Record(toolFinish, false)
		return nil
	}
	if takeover {
		return errors.New("preview_files requires outcome done")
	}
	if len(args.Files) > maxPreviewImages {
		return fmt.Errorf("preview_files takes at most %d pictures", maxPreviewImages)
	}
	images := make([]previewImage, 0, len(args.Files))
	for _, arg := range args.Files {
		file, err := sharedFileMetadata(arg.Path)
		if err != nil {
			return fmt.Errorf("preview_files: %q is not an existing regular file in /share", arg.Path)
		}
		if !isPreviewImage(file.Name) {
			if len(args.Files) > 1 {
				return fmt.Errorf("preview_files: %q is not a JPEG, PNG, WebP or GIF; several files must all be pictures", arg.Path)
			}
			b.Record(toolFinish, false, makePreview(file.Name, map[string]any{"view": "file", "file": file}))
			return nil
		}
		if err := checkPreviewImage(file); err != nil {
			return fmt.Errorf("preview_files: %q %w", arg.Path, err)
		}
		source := strings.TrimSpace(arg.Source)
		if source != "" && !isWebAddress(source) {
			return fmt.Errorf("preview_files: source %q must be an http(s) address", truncateRunes(source, 100))
		}
		images = append(images, previewImage{file, source})
	}
	b.Record(toolFinish, false, makePreview(images[0].File.Name, map[string]any{"view": "images", "images": images}))
	return nil
}

func isPreviewImage(name string) bool {
	return slices.Contains([]string{".jpg", ".jpeg", ".png", ".webp", ".gif"}, strings.ToLower(filepath.Ext(name)))
}

func isWebAddress(address string) bool {
	parsed, err := url.Parse(address)
	return err == nil && len(address) <= 2000 && parsed.User == nil && parsed.Host != "" &&
		(parsed.Scheme == "http" || parsed.Scheme == "https")
}

// checkPreviewImage reads the content type because a failed download often
// saves an error page under a picture's name.
func checkPreviewImage(file sharedFile) error {
	if file.Size > maxPreviewImageBytes {
		return fmt.Errorf("exceeds %d MB; get a smaller version", maxPreviewImageBytes>>20)
	}
	rel, err := sharedRelativePath(file.Path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(sharedFilesDir())
	if err != nil {
		return err
	}
	defer root.Close()
	content, err := openSharedFile(root, rel)
	if err != nil {
		return err
	}
	defer content.Close()
	head, err := io.ReadAll(io.LimitReader(content, 512))
	if err != nil {
		return err
	}
	if !strings.HasPrefix(http.DetectContentType(head), "image/") {
		return errors.New("does not contain a picture; download it again")
	}
	return nil
}
