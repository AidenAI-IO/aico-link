package agent

import (
	"context"
	"errors"
	"strings"

	"aico-agent/internal/useragent"
)

// bindRealtimeUserEngine wraps the existing provider/media loop in the same
// foreground owner used by Classic. No provider protocol is duplicated here.
func (r *Runtime) bindRealtimeUserEngine(handler RealtimeChatHandler) RealtimeChatHandler {
	if handler == nil {
		r.userController.Bind(useragent.Realtime, nil)
		if r.ConfigSnapshot().InputModeOrDefault() != "realtime" {
			return nil
		}
		// Keep the facade installed while reconnecting so HTTP cannot fall
		// through to Classic execution against a realtime-owned transcript.
		return func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
			return nil, useragent.ErrUnavailable
		}
	}
	r.userController.Bind(useragent.Realtime, useragent.EngineFunc[RunRequest, RunResult](func(ctx context.Context, req RunRequest) (RunResult, error) {
		events, err := handler(ctx, RealtimeChatRequest{RequestID: req.RequestID, Message: req.Input})
		if err != nil {
			return RunResult{}, err
		}
		var response strings.Builder
		for {
			select {
			case <-ctx.Done():
				return RunResult{}, ctx.Err()
			case event, ok := <-events:
				if !ok {
					return RunResult{}, errors.New("realtime engine ended without a terminal result")
				}
				if req.realtimeEventHandler != nil {
					req.realtimeEventHandler(event)
				}
				switch event.Type {
				case RealtimeChatEventDelta:
					response.WriteString(event.Delta)
				case RealtimeChatEventDone:
					if event.Response != "" {
						return RunResult{Output: event.Response}, nil
					}
					return RunResult{Output: response.String()}, nil
				case RealtimeChatEventError:
					return RunResult{}, errors.New(event.Error)
				}
			}
		}
	}))
	return func(ctx context.Context, req RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
		mode, epoch := r.userController.Snapshot()
		if mode != useragent.Realtime {
			return nil, useragent.ErrUnavailable
		}
		events := make(chan RealtimeChatEvent, 64)
		go func() {
			defer close(events)
			terminal := false
			_, err := r.userController.SubmitExpected(ctx, RunRequest{Input: req.Message, RequestID: req.RequestID, realtimeEventHandler: func(event RealtimeChatEvent) {
				if event.Type == RealtimeChatEventDone || event.Type == RealtimeChatEventError {
					terminal = true
				}
				select {
				case events <- event:
				case <-ctx.Done():
				}
			}}, useragent.Realtime, epoch)
			if err != nil && !terminal {
				select {
				case events <- RealtimeChatEvent{Type: RealtimeChatEventError, Error: err.Error()}:
				case <-ctx.Done():
				}
			}
		}()
		return events, nil
	}
}
