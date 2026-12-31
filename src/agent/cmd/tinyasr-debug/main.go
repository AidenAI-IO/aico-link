package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"aico-agent/internal/agent"
)

const (
	listenAddr = "127.0.0.1:8877"
	apiHeader  = "X-TinyASR-Debug"
)

//go:embed index.html
var page []byte

type event struct {
	State      string  `json:"state"`
	ID         string  `json:"id,omitempty"`
	Reason     string  `json:"reason,omitempty"`
	RecordedMS int64   `json:"recorded_ms,omitempty"`
	Message    string  `json:"message,omitempty"`
	Result     *result `json:"result,omitempty"`
}

type attempt struct {
	id     string
	stop   context.CancelCauseFunc
	cancel context.CancelFunc
}

type recordOptions struct {
	continuous bool
	silenceMS  int
}

type debugServer struct {
	run func(context.Context, context.Context, recordOptions, func(event)) event

	mu     sync.Mutex
	active *attempt
}

func (s *debugServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("POST /api/record", s.record)
	mux.HandleFunc("POST /api/record/{id}/{action}", s.control)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		if r.Host != listenAddr && r.Host != "localhost:8877" {
			http.Error(w, "Use http://127.0.0.1:8877.", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			origins := r.Header.Values("Origin")
			headers := r.Header.Values(apiHeader)
			if len(headers) != 1 || headers[0] != "1" ||
				(len(origins) != 0 && (len(origins) != 1 || origins[0] != "http://"+r.Host)) {
				http.Error(w, "Only same-origin recording requests are allowed.", http.StatusForbidden)
				return
			}
			if r.ContentLength != 0 {
				http.Error(w, "Unexpected request body.", http.StatusBadRequest)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *debugServer) record(w http.ResponseWriter, r *http.Request) {
	// Require explicit opt-in for open-ended recording. Older pages without
	// a mode parameter still expect the 12-second single-turn behavior.
	q := r.URL.Query()
	opts := recordOptions{silenceMS: agent.DefaultConfig().SilenceMs}
	switch q.Get("mode") {
	case "continuous":
		opts.continuous = true
	case "", "single":
	default:
		http.Error(w, "Invalid recording mode.", http.StatusBadRequest)
		return
	}
	if q.Has("silence_ms") {
		ms, err := strconv.Atoi(q.Get("silence_ms"))
		if err != nil || ms < 250 || ms > 2000 {
			http.Error(w, "Silence must be between 250 and 2000 ms.", http.StatusBadRequest)
			return
		}
		opts.silenceMS = ms
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	micCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	s.mu.Lock()
	if s.active != nil {
		s.mu.Unlock()
		http.Error(w, "Another attempt is in progress. Try again when it finishes.", http.StatusConflict)
		return
	}
	a := &attempt{id: rand.Text(), stop: stop, cancel: cancel}
	s.active = a
	s.mu.Unlock()

	// Only this POST response carries this attempt's events and transcript.
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	enc := json.NewEncoder(w)
	rc := http.NewResponseController(w)
	// Capture state and ASR snapshots arrive from different goroutines.
	var writes sync.Mutex
	send := func(e event) {
		writes.Lock()
		defer writes.Unlock()
		if r.Context().Err() != nil {
			return
		}
		_ = rc.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if enc.Encode(e) != nil || rc.Flush() != nil {
			cancel()
		}
		_ = rc.SetWriteDeadline(time.Time{})
	}
	send(event{State: "starting", ID: a.id})
	last := s.run(ctx, micCtx, opts, send)
	s.mu.Lock()
	// Commit the terminal event under the same lock as Cancel, then allow retry.
	if ctx.Err() != nil {
		last = event{State: "canceled"}
	}
	s.active = nil
	s.mu.Unlock()
	send(last)
}

func (s *debugServer) control(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.active
	if a == nil || r.PathValue("id") != a.id {
		http.NotFound(w, r)
		return
	}
	switch r.PathValue("action") {
	case "stop":
		a.stop(errManualStop)
	case "cancel":
		a.cancel()
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func main() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	helper := filepath.Join(filepath.Dir(exe), "tinyasr_helper")
	audio := agent.NewAudioServiceClient((agent.AudioConfig{}).SocketOrDefault())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	worker := &decoder{path: helper}
	if err := worker.start(ctx); err != nil {
		log.Fatal(err)
	}
	defer worker.close()
	debug := &debugServer{run: (&recorder{audio: audio, worker: worker}).run}
	server := &http.Server{
		Addr:              listenAddr,
		Handler:           debug.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	listener, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		log.Printf("TinyASR Debug: http://%s", listenAddr)
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		log.Printf("HTTP shutdown: %v", err)
	}
}
