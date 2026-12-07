package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Web requests can retry an interrupted POST with the same payload and key.
// A raw user record confirms acceptance even after completion or process restart.
// Clients that omit the header retain the existing request-ID lifecycle.
func (s *Server) claimWebChatDelivery(w http.ResponseWriter, r *http.Request, req ChatRequest) (func(), bool) {
	requestID := req.RequestID
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return func() {}, true
	}
	if key != requestID {
		http.Error(w, "Idempotency-Key must match request_id", http.StatusBadRequest)
		return nil, false
	}
	store := s.rawConversation()
	payload, err := json.Marshal(req)
	if err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return nil, false
	}
	digest := sha256.Sum256(payload)
	fingerprint := string(digest[:])
	store.mu.Lock()
	_, accepted := store.indices["user:"+requestID]
	_, pending := store.webDeliveries[requestID]
	_, unstarted := store.webUnstarted[requestID]
	if unstarted && store.webUnstarted[requestID] != fingerprint {
		store.mu.Unlock()
		http.Error(w, "Idempotency-Key cannot be reused with different input", http.StatusConflict)
		return nil, false
	}
	if pending || (accepted && !unstarted) {
		store.mu.Unlock()
		code := "request_pending"
		if accepted && !unstarted {
			code = "request_already_accepted"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": code, "request_id": requestID})
		return nil, false
	}
	if store.webDeliveries == nil {
		store.webDeliveries = make(map[string]struct{})
	}
	store.webDeliveries[requestID] = struct{}{}
	if store.webUnstarted == nil {
		store.webUnstarted = make(map[string]string)
	}
	store.webUnstarted[requestID] = fingerprint
	store.mu.Unlock()
	return func() {
		store.mu.Lock()
		delete(store.webDeliveries, requestID)
		if _, published := store.indices["user:"+requestID]; !published {
			delete(store.webUnstarted, requestID)
		}
		store.mu.Unlock()
	}, true
}

// Execution must not overtake the durable acceptance used to reject retries
// after a daemon restart. The writer remains the only owner of normal appends.
func (s *Server) confirmWebChatDelivery(ctx context.Context, r *http.Request, requestID string) error {
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) == "" {
		return nil
	}
	store := s.rawConversation()
	if store.persistence != nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := store.persistence.flush(ctx); err != nil {
			return err
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, accepted := store.indices["user:"+requestID]; !accepted {
		return errors.New("conversation was cleared before delivery acceptance")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(store.webUnstarted, requestID)
	return nil
}
