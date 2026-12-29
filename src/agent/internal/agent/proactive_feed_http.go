package agent

import (
	"net/http"
	"strconv"
	"strings"

	"aico-agent/internal/feed"
	"aico-agent/internal/stream"
)

const (
	feedPageDefault = 20
	feedPageMax     = 100
)

type feedPage struct {
	Items      []feed.Item `json:"items"`
	NextBefore string      `json:"next_before,omitempty"`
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
		items, next := service.store.List(limit, strings.TrimSpace(r.URL.Query().Get("before")))
		if items == nil {
			items = []feed.Item{}
		}
		writeJSON(w, feedPage{Items: items, NextBefore: next})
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

// handleFeedItem serves GET and DELETE /api/feed/{id}. A deleted item is
// remembered, so later evaluations do not publish the same matter again.
func (s *Server) handleFeedItem(w http.ResponseWriter, r *http.Request) {
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/feed/"))
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		item, ok := service.store.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, item)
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
