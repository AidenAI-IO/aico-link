package configweb

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProactiveFeedSourcesReportCompanionConnectedApps(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/phone-bridge/status" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"connected": true, "companion": map[string]any{"known": true, "connected_apps": []string{"calendar", "health"}}})
	}))
	defer upstream.Close()
	options := testOptions(t)
	options.AgentHTTPBaseURL = upstream.URL
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/proactive-feed/sources", nil))
	if resp.Code != http.StatusOK || strings.TrimSpace(resp.Body.String()) != `{"connected_apps":["calendar","health"],"known":true}` {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestProactiveFeedSourcesWithoutCompanionFacts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"connected": false})
	}))
	defer upstream.Close()
	options := testOptions(t)
	options.AgentHTTPBaseURL = upstream.URL
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/proactive-feed/sources", nil))
	if resp.Code != http.StatusOK || strings.TrimSpace(resp.Body.String()) != `{"connected_apps":[],"known":false}` {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestProactiveFeedClearProxiesAgentDelete(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodDelete || r.URL.Path != "/api/feed" {
			t.Errorf("upstream request = %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	options := testOptions(t)
	options.AgentHTTPBaseURL = upstream.URL
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/proactive-feed/clear", nil))
	if resp.Code != http.StatusOK || calls != 1 {
		t.Fatalf("status=%d body=%s calls=%d", resp.Code, resp.Body.String(), calls)
	}
	cross := httptest.NewRequest(http.MethodPost, "/api/proactive-feed/clear", nil)
	cross.Header.Set("Sec-Fetch-Site", "cross-site")
	resp = httptest.NewRecorder()
	server.APIHandler().ServeHTTP(resp, cross)
	if resp.Code != http.StatusForbidden || calls != 1 {
		t.Fatalf("cross-site status=%d calls=%d", resp.Code, calls)
	}
}
