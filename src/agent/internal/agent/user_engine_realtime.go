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
	engineMode, _ := r.userController.Snapshot()
	if handler == nil {
		r.userController.Bind(useragent.Realtime, nil)
		r.userController.Bind(useragent.Skydive, nil)
		if engineMode == useragent.Classic {
			return nil
		}
		// Keep the facade installed while reconnecting so HTTP cannot fall
		// through to Classic execution against a realtime-owned transcript.
		return func(context.Context, RealtimeChatRequest) (<-chan RealtimeChatEvent, error) {
			return nil, useragent.ErrUnavailable
		}
	}
	if engineMode == useragent.Classic {
		return nil
	}
	r.userController.Bind(engineMode, useragent.EngineFunc[RunRequest, RunResult](func(ctx context.Context, req RunRequest) (RunResult, error) {
		events, err := handler(ctx, RealtimeChatRequest{RequestID: req.RequestID, Message: req.Input, Attachments: req.Attachments})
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
					req.realtimeEventHandler(ctx, event)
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
		if mode != engineMode {
			return nil, useragent.ErrUnavailable
		}
		events := make(chan RealtimeChatEvent, 64)
		go func() {
			defer close(events)
			var terminal *RealtimeChatEvent
			_, err := r.userController.SubmitExpected(ctx, RunRequest{Input: req.Message, Attachments: req.Attachments, RequestID: req.RequestID, realtimeEventHandler: func(runCtx context.Context, event RealtimeChatEvent) {
				if event.Type == RealtimeChatEventDone || event.Type == RealtimeChatEventError {
					copy := event
					terminal = &copy
					return
				}
				select {
				case events <- event:
				case <-runCtx.Done():
				}
			}}, engineMode, epoch)
			// Terminal publication follows admission release. A stalled HTTP
			// reader can no longer keep the foreground engine occupied.
			if terminal == nil && err != nil {
				terminal = &RealtimeChatEvent{Type: RealtimeChatEventError, Error: err.Error()}
			}
			if terminal != nil {
				select {
				case events <- *terminal:
				case <-ctx.Done():
				}
			}
		}()
		return events, nil
	}
}
