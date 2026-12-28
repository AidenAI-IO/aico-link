package realtimevoice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// dialError reports a failed websocket dial. A rejected upgrade (for example
// an expired key, exhausted quota or unknown model at a gateway) otherwise
// surfaces only as "bad handshake", hiding the HTTP status and reason.
func dialError(label string, resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("%s websocket connect: %w", label, err)
	}
	defer func() {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	detail := ""
	if resp.Body != nil {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		detail = strings.Join(strings.Fields(string(body)), " ")
	}
	if detail == "" {
		return fmt.Errorf("%s websocket connect: %s: %w", label, resp.Status, err)
	}
	return fmt.Errorf("%s websocket connect: %s: %s: %w", label, resp.Status, detail, err)
}

// A close frame makes gorilla's default handler send a close reply before
// ReadMessage returns. Record the reason first so a concurrent audio write
// sees the same cause as the reader, without consuming the error channel.
type socketFailure struct {
	first atomic.Pointer[error]
}

func (f *socketFailure) watchClose(conn *websocket.Conn, closeCause func(error) error) {
	reply := conn.CloseHandler()
	conn.SetCloseHandler(func(code int, text string) error {
		f.record(closeCause(&websocket.CloseError{Code: code, Text: text}))
		return reply(code, text)
	})
}

// transportCloseCause returns the failure behind a read error, or nil when the
// connection ended in an orderly way.
func transportCloseCause(err error) error {
	if normalClose(err) {
		return nil
	}
	return classifyTransportError(err)
}

func (f *socketFailure) record(err error) error {
	if err != nil {
		f.first.CompareAndSwap(nil, &err)
	}
	return f.or(err)
}

// forget drops a recorded error that the session has recovered from, so that
// it does not hide how the session really ends. Other errors are kept.
func (f *socketFailure) forget(err error) {
	if cause := f.first.Load(); cause != nil && *cause == err {
		f.first.CompareAndSwap(cause, nil)
	}
}

func (f *socketFailure) or(fallback error) error {
	if cause := f.first.Load(); cause != nil {
		return *cause
	}
	return fallback
}

type jsonWebSocketTransport struct {
	conn      *websocket.Conn
	label     string
	events    chan Event
	errs      chan error
	done      chan struct{}
	writeGate chan struct{}
	failure   socketFailure
	// closeCause may be replaced before start by providers whose close reasons
	// carry more meaning than the close code.
	closeCause func(error) error
	closeOnce  sync.Once
	closeErr   error
}

func newJSONWebSocketTransport(conn *websocket.Conn, label string, eventBuffer int) *jsonWebSocketTransport {
	transport := &jsonWebSocketTransport{
		conn:      conn,
		label:     label,
		events:    make(chan Event, buffer(eventBuffer)),
		errs:      make(chan error, 1),
		done:      make(chan struct{}),
		writeGate: make(chan struct{}, 1),

		closeCause: transportCloseCause,
	}
	transport.writeGate <- struct{}{}
	return transport
}

func (t *jsonWebSocketTransport) start(translate func([]byte) []Event) {
	go t.readLoop(translate)
}

func (t *jsonWebSocketTransport) Events() <-chan Event  { return t.events }
func (t *jsonWebSocketTransport) Errors() <-chan error  { return t.errs }
func (t *jsonWebSocketTransport) Done() <-chan struct{} { return t.done }

func (t *jsonWebSocketTransport) writeJSON(ctx context.Context, value any) error {
	if ctx == nil {
		return fmt.Errorf("%s: nil context", t.label)
	}
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%s: marshal event: %w", t.label, err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
		return t.failure.or(fmt.Errorf("%s: session is closed", t.label))
	case <-t.writeGate:
	}
	defer func() { t.writeGate <- struct{}{} }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
		return t.failure.or(fmt.Errorf("%s: session is closed", t.label))
	default:
	}
	// A websocket write is a blocking syscall. Closing the connection from a
	// cancellation callback is the only reliable way to interrupt it; the
	// resulting transport shutdown also prevents a partially written request
	// from leaving the session reusable.
	stopCancel := context.AfterFunc(ctx, func() { _ = t.conn.Close() })
	defer stopCancel()
	deadline := time.Now().Add(10 * time.Second)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	_ = t.conn.SetWriteDeadline(deadline)
	defer t.conn.SetWriteDeadline(time.Time{})
	if err := t.conn.WriteMessage(websocket.TextMessage, body); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return t.failure.or(fmt.Errorf("%s websocket write: %w", t.label, err))
	}
	return nil
}

func (t *jsonWebSocketTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.done)
		t.closeErr = t.conn.Close()
	})
	return t.closeErr
}

func (t *jsonWebSocketTransport) readLoop(translate func([]byte) []Event) {
	t.failure.watchClose(t.conn, t.closeCause)
	defer close(t.events)
	defer close(t.errs)
	defer t.closeOnce.Do(func() { close(t.done); _ = t.conn.Close() })
	for {
		_, body, err := t.conn.ReadMessage()
		if err != nil {
			if cause := t.closeCause(err); cause != nil && !errors.Is(err, context.Canceled) {
				select {
				case t.errs <- t.failure.record(cause):
				default:
				}
			}
			return
		}
		for _, event := range translate(body) {
			if event.Kind == EventError {
				t.failure.record(event.Error)
			}
			if event.Kind == EventClosed {
				// A provider may acknowledge session.close without closing
				// the underlying WebSocket. End the stream normally.
				return
			}
			select {
			case t.events <- event:
			case <-t.done:
				return
			}
		}
	}
}
