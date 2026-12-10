package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"aico-agent/internal/stream"
)

// handleRealtimeChatAsync starts a realtime run and retains its result for
// polling after the run releases its cancellation state.
func (s *Server) handleRealtimeChatAsync(w http.ResponseWriter, req ChatRequest, input TurnInput) {
	requestID := req.RequestID
	episodeID := s.runtime.NewEpisodeID()
	userMsg := messageFromTurnInput(input, episodeID, requestID, nil, time.Now())
	pending := &chatPendingResult{messages: make([]Message, 0), history: []Message{userMsg}}

	s.pendingResultsMu.Lock()
	if _, exists := s.pendingResults[requestID]; exists {
		s.pendingResultsMu.Unlock()
		http.Error(w, "request_id already in use", http.StatusConflict)
		return
	}
	s.pendingResults[requestID] = pending
	s.pendingResultsMu.Unlock()

	runCtx, cancel := context.WithCancel(context.Background())
	if !s.registerActiveRunWithoutSteers(requestID, cancel) {
		cancel()
		s.pendingResultsMu.Lock()
		delete(s.pendingResults, requestID)
		s.pendingResultsMu.Unlock()
		http.Error(w, "request_id already in use", http.StatusConflict)
		return
	}
	s.publishMessage(userMsg)
	if s.liveActivity != nil {
		s.liveActivity.StartTask(requestID, input.InputText, s.liveActivityPhoneID(req))
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"request_id": requestID})

	handler := s.realtimeChatHandlerSnapshot()
	go func() {
		defer s.unregisterActiveRun(requestID)
		defer func() {
			time.AfterFunc(60*time.Second, func() {
				s.pendingResultsMu.Lock()
				delete(s.pendingResults, requestID)
				s.pendingResultsMu.Unlock()
			})
		}()

		var response strings.Builder
		finish := func(event RealtimeChatEvent) {
			if event.Response != "" {
				response.Reset()
				response.WriteString(event.Response)
			}
			content := response.String()
			assistant := Message{
				Type:             "assistant",
				EpisodeID:        episodeID,
				RequestID:        requestID,
				Content:          content,
				ReasoningContent: event.ReasoningContent,
				Timestamp:        time.Now(),
			}
			// The semantic stream already presents the reply segment by segment,
			// split at tool calls. The whole text serves the chat result only;
			// recording it again would repeat the segments as one more reply.
			if normalized, ok := normalizePublicMessage(assistant); ok {
				pending.mu.Lock()
				pending.history = append(pending.history, normalized)
				pending.messages = append(pending.messages, normalized)
				// The request's own user and assistant messages are its turn;
				// the shared context may already hold another one.
				pending.turn = append([]Message(nil), pending.history...)
				pending.done = true
				pending.mu.Unlock()
			} else {
				pending.mu.Lock()
				pending.turn = append([]Message(nil), pending.history...)
				pending.done = true
				pending.mu.Unlock()
			}

			if s.collaboration != nil {
				s.collaboration.Record("turn.settled", "foreground", "", requestID,
					map[string]string{"status": "completed", "response_id": event.ResponseID, "text": content},
					&stream.Collaboration{Version: 1, ProviderSessionID: event.ProviderSessionID})
			}
			if s.liveActivity != nil {
				s.liveActivity.CompleteTask(requestID, content)
			}
		}
		fail := func(message string) {
			if s.collaboration != nil {
				s.collaboration.Record("turn.settled", "foreground", "", requestID,
					map[string]string{"status": "failed", "error": message}, nil)
			}
			if strings.TrimSpace(message) == "" {
				message = "realtime chat failed"
			}
			pending.mu.Lock()
			pending.err = message
			pending.done = true
			pending.mu.Unlock()
			if s.liveActivity != nil {
				s.liveActivity.FailTask(requestID)
			}
		}

		if handler == nil {
			fail("realtime voice session is unavailable")
			return
		}
		events, err := handler(runCtx, RealtimeChatRequest{RequestID: requestID, Message: input.InputText})
		if err != nil {
			fail(err.Error())
			return
		}
		for {
			select {
			case <-runCtx.Done():
				fail("request canceled")
				return
			case event, ok := <-events:
				if !ok {
					fail("realtime chat ended without a response")
					return
				}
				switch event.Type {
				case RealtimeChatEventDelta:
					response.WriteString(event.Delta)
				case RealtimeChatEventDone:
					finish(event)
					return
				case RealtimeChatEventError:
					fail(event.Error)
					return
				}
			}
		}
	}()
}

// handleRealtimeChatStream keeps a realtime run registered until the event
// stream ends so cancellation can find and stop it.
func (s *Server) handleRealtimeChatStream(w http.ResponseWriter, r *http.Request, req ChatRequest, input TurnInput) {
	stream, ok := newChatStreamWriter(w)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}
	episodeID := s.runtime.NewEpisodeID()
	userMessage := messageFromTurnInput(input, episodeID, req.RequestID, nil, time.Now())
	runCtx, cancel := context.WithCancel(context.Background())
	if !s.registerActiveRunWithoutSteers(req.RequestID, cancel) {
		cancel()
		http.Error(w, "request_id already in use", http.StatusConflict)
		return
	}
	defer func() {
		s.unregisterActiveRun(req.RequestID)
		cancel()
	}()
	s.publishMessage(userMessage)
	if err := s.confirmWebChatDelivery(r.Context(), r, req.RequestID); err != nil {
		http.Error(w, "Message acceptance could not be persisted", http.StatusServiceUnavailable)
		return
	}
	if s.liveActivity != nil {
		s.liveActivity.StartTask(req.RequestID, input.InputText, s.liveActivityPhoneID(req))
	}

	// Every exit from here must settle the live activity. The stream path used
	// to leave the task at running/planning when the session failed, so the
	// device UI showed a request that never finished.
	//
	// Cancellation settles the task itself: /api/chat/cancel calls CancelTask
	// after canceling the run, and runCtx.Done() reaches this handler at the same
	// time. Settling only the states that are still running keeps a canceled
	// request canceled instead of overwriting it with failed, and publishing one
	// terminal update instead of two.
	finished := false
	finishTask := func(completed bool, text string) {
		if finished || s.liveActivity == nil {
			return
		}
		finished = true
		if completed {
			s.liveActivity.CompleteTask(req.RequestID, text)
			return
		}
		// FailTaskUnlessSettled keeps a task the cancel endpoint already settled as
		// canceled, and publishes no second terminal update.
		s.liveActivity.FailTaskUnlessSettled(req.RequestID)
	}

	handler := s.realtimeChatHandlerSnapshot()
	if handler == nil {
		finishTask(false, "realtime voice session is unavailable")
		stream.Write(ChatStreamEvent{Type: RealtimeChatEventError, RequestID: req.RequestID, EpisodeID: episodeID, Error: "realtime voice session is unavailable", History: s.webHistoryTurnSnapshot()})
		return
	}
	events, err := handler(runCtx, RealtimeChatRequest{RequestID: req.RequestID, Message: input.InputText})
	if err != nil {
		finishTask(false, err.Error())
		stream.Write(ChatStreamEvent{Type: RealtimeChatEventError, RequestID: req.RequestID, EpisodeID: episodeID, Error: err.Error(), History: s.webHistoryTurnSnapshot()})
		return
	}
	var response strings.Builder
	var reasoningContent string
	for {
		select {
		case <-runCtx.Done():
			finishTask(false, "request canceled")
			stream.Write(ChatStreamEvent{Type: RealtimeChatEventError, RequestID: req.RequestID, EpisodeID: episodeID, Error: "request canceled", History: s.webHistoryTurnSnapshot()})
			return
		case event, ok := <-events:
			if !ok {
				finishTask(false, "realtime chat ended without a response")
				stream.Write(ChatStreamEvent{Type: RealtimeChatEventError, RequestID: req.RequestID, EpisodeID: episodeID, Error: "realtime chat ended without a response", History: s.webHistoryTurnSnapshot()})
				return
			}
			switch event.Type {
			case RealtimeChatEventDelta:
				response.WriteString(event.Delta)
				stream.Write(ChatStreamEvent{Type: "assistant_delta", RequestID: req.RequestID, EpisodeID: episodeID, Delta: event.Delta})
			case RealtimeChatEventDone:
				if event.Response != "" {
					response.Reset()
					response.WriteString(event.Response)
				}
				if event.ReasoningContent != "" {
					reasoningContent = event.ReasoningContent
				}
				assistant := Message{
					Type:             "assistant",
					EpisodeID:        episodeID,
					RequestID:        req.RequestID,
					Content:          response.String(),
					ReasoningContent: reasoningContent,
					Timestamp:        time.Now(),
				}
				// As in the async path, the stream presents the reply; the whole
				// text only answers this request.
				if normalized, ok := normalizePublicMessage(assistant); ok {
					history := s.webHistoryTurnSnapshot()
					finishTask(true, normalized.Content)
					stream.Write(ChatStreamEvent{Type: "done", RequestID: req.RequestID, EpisodeID: episodeID, Response: normalized.Content, History: history})
				} else {
					finishTask(true, response.String())
					stream.Write(ChatStreamEvent{Type: "done", RequestID: req.RequestID, EpisodeID: episodeID, Response: response.String(), History: s.webHistoryTurnSnapshot()})
				}
				return
			case RealtimeChatEventError:
				finishTask(false, event.Error)
				stream.Write(ChatStreamEvent{Type: RealtimeChatEventError, RequestID: req.RequestID, EpisodeID: episodeID, Error: event.Error, History: s.webHistoryTurnSnapshot()})
				return
			}
		}
	}
}
