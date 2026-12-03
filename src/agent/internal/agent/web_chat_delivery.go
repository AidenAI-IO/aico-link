package agent

import (
	"encoding/json"
	"net/http"
	"strings"
)

// Web requests can retry an interrupted POST with the same payload and key.
// A raw user record confirms acceptance even after completion or process restart.
// Clients that omit the header retain the existing request-ID lifecycle.
func (s *Server) claimWebChatDelivery(w http.ResponseWriter, r *http.Request, requestID string) (func(), bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		return func() {}, true
	}
	if key != requestID {
		http.Error(w, "Idempotency-Key must match request_id", http.StatusBadRequest)
		return nil, false
	}
	store := s.rawConversation()
	store.mu.Lock()
	_, accepted := store.indices["user:"+requestID]
	_, pending := store.webDeliveries[requestID]
	if accepted || pending {
		store.mu.Unlock()
		code := "request_pending"
		if accepted {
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
	store.mu.Unlock()
	return func() { store.mu.Lock(); delete(store.webDeliveries, requestID); store.mu.Unlock() }, true
}
