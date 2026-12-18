package tailscale

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClientUsesOnlyItsUnixSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "tailscaled.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "local-tailscaled.sock" || r.Header.Get("Origin") != "" || r.URL.Path != "/localapi/v0/status" {
			t.Errorf("incorrect LocalAPI request: %+v", r)
		}
		_, _ = w.Write([]byte(`{"BackendState":"Stopped"}`))
	})}
	defer server.Close()
	go server.Serve(listener)
	client := NewClient(socket)
	defer client.http.CloseIdleConnections()
	status, err := client.Status(context.Background())
	if err != nil || status.State != "Stopped" {
		t.Fatalf("Unix socket status failed: %+v %v", status, err)
	}
}

func TestStatusExposesOnlyPrivateAccessDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/status" {
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"BackendState":"Running","Version":"1.106.6","AuthURL":"https://login.tailscale.com/a/owner-only","TailscaleIPs":["127.0.0.1","fd7a:115c:a1e0::1","100.100.1.2"],"PrivateKey":"never-expose","Self":{"DNSName":"board.example.ts.net."},"Peer":{"map-key-not-for-browser":{"ID":"node-a","HostName":"laptop","CurAddr":"203.0.113.4:1234","Active":true,"Online":true},"b":{"ID":"node-b","HostName":"phone","Relay":"sin","Active":true,"Online":true},"c":{"ID":"node-c","HostName":"tablet","PeerRelay":"100.100.1.3:40000:vni:1","Active":true,"Online":true},"d":{"HostName":"offline","Active":false,"Online":false}}}`))
	}))
	defer server.Close()
	c := &Client{http: server.Client(), base: server.URL}
	status, err := c.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.IPv4 != "100.100.1.2" || status.DNSName != "board.example.ts.net" || status.LoginURL != "https://login.tailscale.com/a/owner-only" {
		t.Fatalf("incorrect status: %+v", status)
	}
	if !reflect.DeepEqual(status.Peers, []Peer{{ID: "node-a", Name: "laptop", Connection: "direct"}, {ID: "node-b", Name: "phone", Connection: "relay"}, {ID: "node-c", Name: "tablet", Connection: "peer-relay"}}) {
		t.Fatalf("incorrect connections: %+v", status.Peers)
	}
	data, _ := json.Marshal(status)
	if strings.Contains(string(data), "203.0.113.4") || strings.Contains(string(data), "never-expose") || strings.Contains(string(data), "map-key-not-for-browser") {
		t.Fatal("status leaked daemon identity or endpoints")
	}
}

func TestConnectUsesInteractiveLoginAndDeviceOnlyPreferences(t *testing.T) {
	for _, state := range []string{"NeedsLogin", "Stopped", "Starting", "NeedsMachineAuth", "Running"} {
		t.Run(state, func(t *testing.T) {
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.URL.Path {
				case "/localapi/v0/prefs":
					var p map[string]any
					if json.NewDecoder(r.Body).Decode(&p) != nil {
						t.Error("invalid preferences")
					}
					for _, name := range []string{"CorpDNS", "RouteAll", "RunSSH"} {
						if p[name] != false || p[name+"Set"] != true {
							t.Errorf("%s not disabled: %v", name, p)
						}
					}
					if p["WantRunning"] != true || p["ExitNodeID"] != "" || p["NetfilterMode"] != float64(0) {
						t.Errorf("unexpected network preferences: %v", p)
					}
					_, _ = w.Write([]byte(`{}`))
				case "/localapi/v0/status":
					_, _ = w.Write([]byte(`{"BackendState":"` + state + `"}`))
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			c := &Client{http: server.Client(), base: server.URL}
			if err := c.Connect(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := []string{"PATCH /localapi/v0/prefs", "GET /localapi/v0/status"}
			if state == "NeedsLogin" {
				want = append(want, "POST /localapi/v0/login-interactive")
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("calls %v, want %v", calls, want)
			}
		})
	}
}

func TestConnectWaitsForProfileRestoreWithoutForcingReauthentication(t *testing.T) {
	for _, test := range []struct {
		name, state, loginURL string
		login                 bool
	}{
		{name: "saved login", state: "Running"},
		{name: "new enrollment", state: "NeedsLogin", login: true},
		{name: "pending authorization", state: "NeedsLogin", loginURL: "https://login.tailscale.com/a/pending"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var reads, logins int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "PATCH /localapi/v0/prefs":
					_, _ = w.Write([]byte(`{}`))
				case "GET /localapi/v0/status":
					reads++
					if reads == 1 {
						_, _ = w.Write([]byte(`{"BackendState":"NoState"}`))
					} else {
						_ = json.NewEncoder(w).Encode(map[string]string{"BackendState": test.state, "AuthURL": test.loginURL})
					}
				case "POST /localapi/v0/login-interactive":
					logins++
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("connection reset or unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			client := &Client{http: server.Client(), base: server.URL}
			if err := client.Connect(context.Background()); err != nil {
				t.Fatal(err)
			}
			if reads < 2 || (logins == 1) != test.login || logins > 1 {
				t.Fatalf("profile restore requested login incorrectly: reads=%d logins=%d", reads, logins)
			}
		})
	}
}

func TestConnectCancellationWhileRestoringDoesNotRequestLogin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PATCH /localapi/v0/prefs":
			_, _ = w.Write([]byte(`{}`))
		case "GET /localapi/v0/status":
			_, _ = w.Write([]byte(`{"BackendState":"NoState"}`))
			cancel()
		default:
			t.Errorf("initialization requested interactive login: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := &Client{http: server.Client(), base: server.URL}
	if err := client.Connect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation did not stop the profile wait: %v", err)
	}
}

func TestStatusRejectsUnsafeLoginLinksAndDaemonErrors(t *testing.T) {
	for _, link := range []string{"http://login.tailscale.com/a/key", "javascript:alert(1)", "https://login.tailscale.com.evil.test/a/key", "https://user@login.tailscale.com/a/key", "https://example.test/a/key"} {
		t.Run(link, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"BackendState": "NeedsLogin", "AuthURL": link})
			}))
			defer server.Close()
			status, err := (&Client{http: server.Client(), base: server.URL}).Status(context.Background())
			if err != nil || status.LoginURL != "" {
				t.Fatalf("unsafe link exposed: %+v %v", status, err)
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "sensitive daemon output", 503) }))
	defer server.Close()
	err := (&Client{http: server.Client(), base: server.URL}).Logout(context.Background())
	if err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unredacted daemon error: %v", err)
	}
}
