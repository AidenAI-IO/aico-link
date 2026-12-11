package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"aico-agent/internal/logging"
	"aico-agent/internal/providerretry"
	"github.com/tmc/langchaingo/llms"
)

type providerRetryContextKey struct{}
type singleModelAttemptKey struct{}

func singleModelAttempt(ctx context.Context) bool {
	once, _ := ctx.Value(singleModelAttemptKey{}).(bool)
	return once
}

type providerRetryAttempt struct {
	statusCode        int
	retryAfter        time.Duration
	streamIdleTimeout time.Duration
}

func providerRetryManaged(ctx context.Context) bool {
	_, managed := ctx.Value(providerRetryContextKey{}).(*providerRetryAttempt)
	return managed
}

type providerRetryPolicy struct {
	maxRetries     int
	retryDelayBase time.Duration
	requestTimeout time.Duration
}

// errProviderOutage wraps a caller deadline that expired while withProviderRetry
// was already retrying provider failures, so callers can distinguish a provider
// outage from work that ran out of time while the model kept responding.
var errProviderOutage = errors.New("provider outage exhausted request deadline")

func providerRetryContextErr(ctx context.Context, lastRetryableErr error) error {
	err := ctx.Err()
	if lastRetryableErr != nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errProviderOutage, err)
	}
	return err
}

func defaultProviderRetryPolicy() providerRetryPolicy {
	return providerRetryPolicy{maxRetries: 5, retryDelayBase: 2 * time.Second, requestTimeout: defaultLLMHTTPTimeout}
}

// withProviderRetry gives each non-streaming attempt its own timeout, while the
// caller's cancellation/deadline bounds the entire operation. Streaming calls
// retain their caller-controlled lifetime and cannot replay delivered output.
func withProviderRetry[T any](ctx context.Context, policy providerRetryPolicy, options []llms.CallOption, call func(context.Context, []llms.CallOption) (T, error)) (T, error) {
	var zero T
	callOpts := llms.CallOptions{}
	for _, option := range options {
		option(&callOpts)
	}
	streaming := callOpts.StreamingFunc != nil || callOpts.StreamingReasoningFunc != nil
	var outputDelivered atomic.Bool
	guardedOptions := append([]llms.CallOption(nil), options...)
	if stream := callOpts.StreamingFunc; stream != nil {
		guardedOptions = append(guardedOptions, llms.WithStreamingFunc(func(ctx context.Context, chunk []byte) error {
			if len(chunk) > 0 {
				outputDelivered.Store(true)
			}
			err := stream(ctx, chunk)
			if err != nil {
				outputDelivered.Store(true)
			}
			return err
		}))
	}
	if stream := callOpts.StreamingReasoningFunc; stream != nil {
		guardedOptions = append(guardedOptions, llms.WithStreamingReasoningFunc(func(ctx context.Context, reasoning, chunk []byte) error {
			if len(reasoning) > 0 || len(chunk) > 0 {
				outputDelivered.Store(true)
			}
			err := stream(ctx, reasoning, chunk)
			if err != nil {
				outputDelivered.Store(true)
			}
			return err
		}))
	}
	var lastRetryableErr error
	for attempt := 0; ; attempt++ {
		if err := providerRetryContextErr(ctx, lastRetryableErr); err != nil {
			return zero, err
		}
		state := &providerRetryAttempt{}
		if streaming {
			state.streamIdleTimeout = policy.requestTimeout
		}
		attemptCtx := context.WithValue(ctx, providerRetryContextKey{}, state)
		cancel := func() {}
		if !streaming && policy.requestTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(attemptCtx, policy.requestTimeout)
		}
		result, err := call(attemptCtx, guardedOptions)
		cancel()
		if err == nil {
			return result, nil
		}
		if ctxErr := providerRetryContextErr(ctx, lastRetryableErr); ctxErr != nil {
			return zero, ctxErr
		}
		if singleModelAttempt(ctx) || attempt >= policy.maxRetries || outputDelivered.Load() || !isRetryableProviderError(err, state.statusCode) {
			return result, err
		}
		lastRetryableErr = err
		delay := time.Duration(attempt+1) * policy.retryDelayBase
		if state.retryAfter > delay {
			delay = state.retryAfter
		}
		logging.Warnf("agent", "provider_retry", "request failed on attempt %d/%d; retrying after %v: %v", attempt+1, policy.maxRetries+1, delay, err)
		if err := sleepWithContext(ctx, delay); err != nil {
			if ctxErr := providerRetryContextErr(ctx, lastRetryableErr); ctxErr != nil {
				return zero, ctxErr
			}
			return zero, err
		}
	}
}

func isRetryableProviderError(err error, httpStatus int) bool {
	if err == nil || errors.Is(err, context.Canceled) || isProviderContextExceededError(err) {
		return false
	}
	// Anthropic retains its separate semantic-response repair budget. Its
	// transient stream failures use the shared provider budget instead.
	var protocolErr *anthropicResponseProtocolError
	if errors.As(err, &protocolErr) {
		return false
	}
	var streamErr *anthropicStreamError
	if errors.As(err, &streamErr) {
		if streamErr.outputDelivered {
			return false
		}
		if streamErr.retryable {
			return true
		}
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		return shouldRetryHTTPStatus(statusErr.HTTPStatusCode())
	}
	// Some SDKs (such as Ollama) do not expose their status in a public error
	// interface, so the shared HTTP transport also records the response status.
	if httpStatus >= 400 {
		return shouldRetryHTTPStatus(httpStatus)
	}
	return errors.Is(err, errInteractionsStreamIncomplete) || providerretry.Retryable(err)
}

func providerRetryAfter(header string, now time.Time) time.Duration {
	return providerretry.RetryAfter(header, now)
}
