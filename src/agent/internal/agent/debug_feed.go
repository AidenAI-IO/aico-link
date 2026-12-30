package agent

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// handleDebugFeed serves GET /api/debug/feed: the configuration, schedule,
// run state, items and recent runs of the proactive feed, without the calls
// of each run.
func (s *Server) handleDebugFeed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	writeJSON(w, service.debugSnapshot())
}

// handleDebugFeedRun serves POST /api/debug/feed/run with {"full": bool}. It
// starts a real evaluation, which commits and notifies as a scheduled one
// would, and answers before it finishes.
func (s *Server) handleDebugFeedRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Full bool `json:"full"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	// An empty body runs a regular check; anything after the object is malformed.
	err := decoder.Decode(&req)
	switch {
	case errors.Is(err, io.EOF):
		err = nil
	case err == nil && !errors.Is(decoder.Decode(&struct{}{}), io.EOF):
		err = errors.New("unexpected data after the request")
	}
	if err != nil {
		http.Error(w, "invalid run request", http.StatusBadRequest)
		return
	}
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	if err := service.RequestRun(req.Full); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errFeedBusy) || errors.Is(err, errFeedDisabled) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleDebugFeedRunDetail serves GET /api/debug/feed/runs/{id}: one recent
// evaluation or delivery with its calls, and the material of the latest
// evaluation.
func (s *Server) handleDebugFeedRunDetail(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/debug/feed/runs/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	service := s.proactiveFeed(w)
	if service == nil {
		return
	}
	run, ok := service.debug.detail(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, run)
}
