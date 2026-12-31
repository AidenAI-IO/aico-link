package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRecordingRequestGuards(t *testing.T) {
	var starts int
	s := &debugServer{run: func(context.Context, context.Context, recordOptions, func(event)) event {
		starts++
		return event{State: "done"}
	}}
	h := s.handler()
	for _, tc := range []struct {
		name, method, host, path, origin, header string
		status, starts                           int
	}{
		{"page is passive", "GET", listenAddr, "/", "", "", 200, 0},
		{"rebound host", "POST", "example.com:8877", "/api/record", "http://example.com:8877", "1", 403, 0},
		{"different port", "POST", listenAddr, "/api/record", "http://127.0.0.1:8878", "1", 403, 0},
		{"opaque origin", "POST", listenAddr, "/api/record", "null", "1", 403, 0},
		{"form submission", "POST", listenAddr, "/api/record", "http://" + listenAddr, "", 403, 0},
		{"GET cannot record", "GET", listenAddr, "/api/record", "", "1", 405, 0},
		{"unknown mode", "POST", listenAddr, "/api/record?mode=unknown", "", "1", 400, 0},
		{"invalid silence", "POST", listenAddr, "/api/record?silence_ms=2001", "", "1", 400, 0},
		{"same origin", "POST", "localhost:8877", "/api/record", "http://localhost:8877", "1", 200, 1},
		{"local CLI", "POST", listenAddr, "/api/record", "", "1", 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starts = 0
			w := httptest.NewRecorder()
			r := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.header != "" {
				r.Header.Set(apiHeader, tc.header)
			}
			h.ServeHTTP(w, r)
			if w.Code != tc.status || starts != tc.starts {
				t.Fatalf("status/starts = %d/%d, want %d/%d", w.Code, starts, tc.status, tc.starts)
			}
		})
	}
}

func TestAttemptControlAndResultIsolation(t *testing.T) {
	s := &debugServer{run: func(ctx, mic context.Context, _ recordOptions, _ func(event)) event {
		<-mic.Done()
		if context.Cause(mic) != errManualStop {
			return event{State: "error", Message: "stop did not flush"}
		}
		return event{State: "done", Result: &result{Transcript: "你好"}}
	}}
	server := httptest.NewServer(s.handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	post := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = listenAddr
		req.Header.Set(apiHeader, "1")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	a := post("/api/record")
	d := json.NewDecoder(a.Body)
	var started, final event
	if err := d.Decode(&started); err != nil || started.ID == "" {
		t.Fatalf("expected starting event with ID, got %+v: %v", started, err)
	}
	if got := post("/api/record").StatusCode; got != http.StatusConflict {
		t.Fatalf("second tab got HTTP %d, want conflict", got)
	}
	if got := post("/api/record/another-id/stop").StatusCode; got != http.StatusNotFound {
		t.Fatalf("unrelated stop got HTTP %d, want not found", got)
	}
	if got := post("/api/record/" + started.ID + "/stop").StatusCode; got != http.StatusNoContent {
		t.Fatalf("owner stop got HTTP %d, want no content", got)
	}
	if err := d.Decode(&final); err != nil || final.Result == nil || final.Result.Transcript != "你好" {
		t.Fatalf("owner did not receive result: %+v: %v", final, err)
	}
	b := post("/api/record")
	d = json.NewDecoder(b.Body)
	var next event
	if err := d.Decode(&next); err != nil || next.ID == "" || next.ID == started.ID || next.Result != nil {
		t.Fatalf("new attempt inherited state: %+v: %v", next, err)
	}
	if got := post("/api/record/" + next.ID + "/cancel").StatusCode; got != http.StatusNoContent {
		t.Fatalf("cancel got HTTP %d, want no content", got)
	}
	final = event{}
	if err := d.Decode(&final); err != nil || final.State != "canceled" || final.Result != nil {
		t.Fatalf("cancel did not discard result: %+v: %v", final, err)
	}
}

func TestParseResult(t *testing.T) {
	got := parseResult([]byte("你好，世界！\r\n"), []byte(strings.Join([]string{
		"backend=rknn",
		"frontend=rknn",
		"joiner=rknn calls=25 rechecks=2",
		"contexts=11 cma_before_kib=19360 cma_peak_kib=59976 frontend_ms=73 bind_ms=0 layers_ms=1337",
		"cpu_layers=4 cpu_layers_ms=1101",
		"audio=3.576s load=0.101s decode=0.000s RTF=0.011",
		"VmHWM:    83352 kB",
		"token 40 ▁你",
		"token 70 好 世界",
		"token -2 invalid",
		"token bad invalid",
		"backend=unknown",
	}, "\n")))
	if got.Transcript != "你好，世界！" || got.Backend != "rknn" || got.PeakKiB != 83352 {
		t.Fatalf("unexpected result: %+v", got)
	}
	if got.Joiner != "RKNN · 2/25 CPU rechecks" || got.Frontend != "rknn" ||
		got.Contexts != 11 || got.CMAKiB != 40616 || got.FrontendMS != 73 || got.LayersMS != 1337 ||
		got.CPULayers != 4 || got.CPULayerMS != 1101 {
		t.Fatalf("missing RKNN metrics: %+v", got)
	}
	if got.AudioS == nil || *got.AudioS != 3.576 || got.LoadS == nil || *got.LoadS != 0.101 ||
		got.DecodeS == nil || *got.DecodeS != 0 || got.RTF == nil || *got.RTF != 0.011 {
		t.Fatalf("missing or incorrect benchmark values: %+v", got)
	}
	if len(got.Tokens) != 2 || got.Tokens[0] != (token{40, "▁你"}) || got.Tokens[1] != (token{70, "好 世界"}) {
		t.Fatalf("unexpected tokens: %+v", got.Tokens)
	}
}
