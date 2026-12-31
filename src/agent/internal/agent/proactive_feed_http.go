package agent

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"aico-agent/internal/feed"
	"aico-agent/internal/stream"
)

const (
	feedPageDefault = 20
	feedPageMax     = 100
)

type feedItemResponse struct {
	feed.Item
	Feedback *string `json:"feedback"`
}

func itemResponse(item feed.Item, value string) feedItemResponse {
	out := feedItemResponse{Item: item}
	if value != "" {
		out.Feedback = &value
	}
	return out
}

type feedPage struct {
	Items      []feedItemResponse `json:"items"`
	NextBefore string             `json:"next_before,omitempty"`
}

// handleFeed serves GET /api/feed?limit=20&before=<cursor>, newest first, and
// DELETE /api/feed, which removes every item.
func (s *Server) handleFeed(w http.ResponseWriter, r *http.Request) {
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	switch r.Method {
	case http.MethodGet:
		limit := feedPageDefault
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 {
				http.Error(w, "limit must be a positive integer", http.StatusBadRequest)
				return
			}
			limit = min(parsed, feedPageMax)
		}
		snapshot := service.store.Snapshot()
		items, next := snapshot.List(limit, strings.TrimSpace(r.URL.Query().Get("before")))
		page := feedPage{Items: make([]feedItemResponse, len(items)), NextBefore: next}
		for i, it := range items {
			page.Items[i] = itemResponse(it, snapshot.Feedback(it.ID))
		}
		writeJSON(w, page)
	case http.MethodDelete:
		if err := service.ClearItems(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleFeedItem serves /api/feed/{id} and its /feedback subresource.
// Deleting the item records a dismissal. Withdrawing feedback leaves it live.
func (s *Server) handleFeedItem(w http.ResponseWriter, r *http.Request) {
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	id, feedback := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/feed/"), "/feedback")
	id = strings.TrimSpace(id)
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if feedback {
		service.handleFeedback(w, r, id)
		return
	}
	switch r.Method {
	case http.MethodGet:
		snapshot := service.store.Snapshot()
		i := slices.IndexFunc(snapshot.Items, func(it feed.Item) bool { return it.ID == id })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, itemResponse(snapshot.Items[i], snapshot.Feedback(id)))
	case http.MethodDelete:
		deleted, err := service.Delete(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !deleted {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (service *proactiveFeedService) handleFeedback(w http.ResponseWriter, r *http.Request, id string) {
	var err error
	switch r.Method {
	case http.MethodPut:
		var body struct {
			Value string `json:"value"`
		}
		raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if readErr != nil || decodeStrictJSONObject(string(raw), &body) != nil {
			http.Error(w, "expected a feedback value", http.StatusBadRequest)
			return
		}
		var it feed.Item
		it, err = service.SetFeedback(id, body.Value)
		if err == nil {
			writeJSON(w, itemResponse(it, body.Value))
			return
		}
	case http.MethodDelete:
		err = service.store.WithdrawFeedback(id)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, feed.ErrFeedbackTarget):
		http.NotFound(w, r)
	case errors.Is(err, feed.ErrFeedbackValue):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleFeedPreferences(w http.ResponseWriter, r *http.Request) {
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	prefs := service.store.Snapshot().Preferences(service.feedbackSources(service.config()))
	if prefs == nil {
		prefs = &feed.Preferences{}
	}
	writeJSON(w, map[string]any{"feed_preferences": prefs})
}

func (s *Server) handleResetFeedFeedback(w http.ResponseWriter, r *http.Request) {
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := service.store.ResetFeedback(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) proactiveFeed(w http.ResponseWriter) *proactiveFeedService {
	var service *proactiveFeedService
	if s.runtime != nil {
		service = s.runtime.ProactiveFeed()
	}
	if service == nil {
		http.Error(w, "proactive feed is not running", http.StatusServiceUnavailable)
	}
	return service
}

// announceFeedUpdated tells clients to reload the feed.
func (s *Server) announceFeedUpdated() {
	if s.semanticEvents == nil {
		return
	}
	event := stream.NewEvent(stream.EventIdentity{}, stream.EventFeedUpdated, map[string]any{})
	event.Visibility = stream.VisibilityUser
	if err := s.semanticEvents.Publish(event); err != nil && s.logger != nil {
		s.logger.Warn("publish feed update event: %v", err)
	}
}
