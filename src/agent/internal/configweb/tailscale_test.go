package configweb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/lanaccess"
	"aico-agent/internal/tailscale"
)

type fakeTailscale struct {
	status    tailscale.Status
	connected int
	loggedOut int
	fail      error
}

func (f *fakeTailscale) Status(context.Context) (tailscale.Status, error) { return f.status, nil }
func (f *fakeTailscale) Connect(context.Context) error                    { f.connected++; return f.fail }
func (f *fakeTailscale) Logout(context.Context) error                     { f.loggedOut++; return f.fail }

func tailscaleTestServer(t *testing.T) (*Server, *fakeTailscale, string) {
	t.Helper()
	s, _ := newLANAccessServer(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "calls")
	s.options.TailscaleTUNPath = "/dev/null"
	s.options.TailscaleEnabledPath = filepath.Join(dir, "enabled")
	s.options.TailscaleBinaryPath = filepath.Join(dir, "tailscaled")
	s.options.TailscaleControlScript = filepath.Join(dir, "control")
	for path, body := range map[string]string{
		s.options.TailscaleBinaryPath:    "#!/bin/sh\nexit 0\n",
		s.options.TailscaleControlScript: "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + marker + "'\nif [ \"$1\" = start ]; then touch '" + s.options.TailscaleEnabledPath + "'; else rm -f '" + s.options.TailscaleEnabledPath + "'; fi\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeTailscale{status: tailscale.Status{State: "Running", IPv4: "100.100.1.2", Peers: []tailscale.Peer{}}}
	s.tailscaleClient = fake
	return s, fake, marker
}

func requestTailscale(s *Server, method, path string, usb bool, origin string, ctx context.Context) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://192.168.42.1"+path, nil)
	r = r.WithContext(lanaccess.WithUSB(ctx, usb))
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	s.APIHandler().ServeHTTP(w, r)
	return w
}

func TestTailscaleOwnershipAndConnectionPrerequisites(t *testing.T) {
	s, f, marker := tailscaleTestServer(t)
	ctx := context.Background()
	if w := requestTailscale(s, "GET", "/api/network/tailscale", false, "", ctx); w.Code != 403 {
		t.Fatal("unauthenticated client could read enrollment state")
	}
	for _, test := range []struct {
		path, origin string
		usb          bool
		code         int
	}{
		{"/api/network/tailscale/connect", "", false, 403},
		{"/api/network/tailscale/connect", "https://other.test", true, 403},
		{"/api/network/tailscale/connect", "", true, 409},
	} {
		w := requestTailscale(s, "POST", test.path, test.usb, test.origin, ctx)
		if w.Code != test.code {
			t.Fatalf("status %d want %d: %s", w.Code, test.code, w.Body.String())
		}
	}
	if f.connected != 0 {
		t.Fatal("unauthorized connection reached daemon")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("unauthorized request changed service")
	}
	if err := s.lanAccess.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := s.lanAccess.SetPassword("correct horse"); err != nil {
		t.Fatal(err)
	}
	w := requestTailscale(s, "POST", "/api/network/tailscale/connect", true, "", ctx)
	if w.Code != 200 || f.connected != 1 {
		t.Fatalf("connect: %d %s", w.Code, w.Body.String())
	}
	var response tailscaleStatus
	if json.Unmarshal(w.Body.Bytes(), &response) != nil || response.AgentURL != "http://100.100.1.2:8080/" || !response.Enabled {
		t.Fatalf("incorrect access addresses: %s", w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("login state may be cached")
	}
}

func TestTailscaleEnrollmentConflictsWithSecurityChanges(t *testing.T) {
	s, f, marker := tailscaleTestServer(t)
	s.lanAccessMu.Lock()
	w := requestTailscale(s, "POST", "/api/network/tailscale/connect", true, "", context.Background())
	s.lanAccessMu.Unlock()
	if w.Code != 409 || f.connected != 0 {
		t.Fatalf("enrollment raced a security update: %d", w.Code)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("busy security settings still started networking")
	}
}

func TestTailscaleDisconnectCompletesAfterCallerCancellation(t *testing.T) {
	s, f, marker := tailscaleTestServer(t)
	if err := os.WriteFile(s.options.TailscaleEnabledPath, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := requestTailscale(s, "POST", "/api/network/tailscale/disconnect", true, "", ctx)
	if w.Code != 200 {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(s.options.TailscaleEnabledPath); !os.IsNotExist(err) {
		t.Fatal("disconnect retained autostart marker")
	}
	data, _ := os.ReadFile(marker)
	if string(data) != "stop\n" || f.loggedOut != 0 {
		t.Fatalf("disconnect did not only stop the service: calls=%s logouts=%d", data, f.loggedOut)
	}
}

func TestTailscaleLogoutStopsServiceEvenWhenDaemonFails(t *testing.T) {
	s, f, marker := tailscaleTestServer(t)
	f.fail = errors.New("private login URL")
	w := requestTailscale(s, "DELETE", "/api/network/tailscale/session", true, "", context.Background())
	data, _ := os.ReadFile(marker)
	if w.Code != 503 || f.loggedOut != 1 || string(data) != "start\nstop\n" || strings.Contains(w.Body.String(), "private login") {
		t.Fatalf("logout failed unsafely: %d %s %s", w.Code, w.Body.String(), data)
	}
}

func TestTailscaleMissingFirmwareAndMaintenance(t *testing.T) {
	s, f, _ := tailscaleTestServer(t)
	s.options.TailscaleTUNPath = filepath.Join(t.TempDir(), "missing")
	w := requestTailscale(s, "GET", "/api/network/tailscale", true, "", context.Background())
	if w.Code != 200 || !strings.Contains(w.Body.String(), "NeedsFirmwareUpdate") {
		t.Fatalf("missing TUN not reported: %d %s", w.Code, w.Body.String())
	}
	w = requestTailscale(s, "POST", "/api/network/tailscale/connect", true, "", context.Background())
	if w.Code != 503 || f.connected != 0 {
		t.Fatal("connection allowed without firmware support")
	}
	lease, err := s.maintenance.begin("backup", "test", false)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	w = requestTailscale(s, "POST", "/api/network/tailscale/connect", true, "", context.Background())
	if w.Code != 423 {
		t.Fatalf("maintenance did not block enrollment: %d", w.Code)
	}
}

func TestTailscaleRetriesStopWhenRequiredSecurityIsRemoved(t *testing.T) {
	for _, password := range []bool{false, true} {
		t.Run(map[bool]string{false: "LAN disabled", true: "password cleared"}[password], func(t *testing.T) {
			s, _, marker := tailscaleTestServer(t)
			if err := s.lanAccess.SetEnabled(true); err != nil {
				t.Fatal(err)
			}
			if err := s.lanAccess.SetPassword("correct horse"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.options.TailscaleEnabledPath, []byte("1"), 0600); err != nil {
				t.Fatal(err)
			}
			failOnce := filepath.Join(t.TempDir(), "fail-stop")
			if err := os.WriteFile(failOnce, nil, 0600); err != nil {
				t.Fatal(err)
			}
			script, err := os.ReadFile(s.options.TailscaleControlScript)
			if err != nil {
				t.Fatal(err)
			}
			script = append(script, []byte("if [ -f '"+failOnce+"' ]; then rm -f '"+failOnce+"'; exit 1; fi\n")...)
			if err := os.WriteFile(s.options.TailscaleControlScript, script, 0755); err != nil {
				t.Fatal(err)
			}
			if password {
				if err := s.lanAccess.ClearPassword(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := s.lanAccess.SetEnabled(false); err != nil {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest("POST", "http://192.168.42.1/", nil)
			for _, wantSynced := range []bool{false, true} {
				response := httptest.NewRecorder()
				s.writeLANAccessResult(response, r)
				var status map[string]any
				if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
					t.Fatal(err)
				}
				if status["system_synced"] != wantSynced {
					t.Fatalf("stop retry reported incorrect sync state: %s", response.Body.String())
				}
				if _, err := os.Stat(s.options.TailscaleEnabledPath); !os.IsNotExist(err) {
					t.Fatal("stop failure retained the autostart marker")
				}
			}
			data, _ := os.ReadFile(marker)
			if string(data) != "stop\nstop\n" {
				t.Fatalf("security change did not retry stopping remote access: %s", data)
			}
		})
	}
}

func TestTailscaleSettingsURLUsesListenerPort(t *testing.T) {
	s, _, _ := tailscaleTestServer(t)
	for _, test := range []struct {
		port int
		url  string
	}{{80, "http://100.100.1.2/"}, {8081, "http://100.100.1.2:8081/"}} {
		s.options.Port = test.port
		status := s.tailscaleStatus(context.Background())
		if status.SettingsURL != test.url || status.AgentURL != "http://100.100.1.2:8080/" {
			t.Fatalf("port %d returned incorrect access links: %+v", test.port, status)
		}
	}
}

func TestTailscaleCancelledStartCleansUpWithIndependentContext(t *testing.T) {
	s, _, calls := tailscaleTestServer(t)
	pending := filepath.Join(t.TempDir(), "pending-start")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + calls + "'\n" +
		"case \"$1\" in\nstart) touch '" + s.options.TailscaleEnabledPath + "' '" + pending + "'; kill -STOP $$ ;;\n" +
		"stop) rm -f '" + s.options.TailscaleEnabledPath + "' '" + pending + "' ;;\nesac\n"
	if err := os.WriteFile(s.options.TailscaleControlScript, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.controlTailscale(ctx, "start") }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(pending); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("start helper did not reach the pending state")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled start reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled start did not finish cleanup")
	}
	for _, path := range []string{s.options.TailscaleEnabledPath, pending} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("cancelled start left remote access enabled: %s", path)
		}
	}
	data, _ := os.ReadFile(calls)
	if string(data) != "start\nstop\n" {
		t.Fatalf("cancelled start did not stop the pending systemd job: %s", data)
	}
}
