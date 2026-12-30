package configweb

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"aico-agent/internal/localtls"
)

func newLANAccessServer(t *testing.T) (*Server, string) {
	t.Helper()
	options := testOptions(t)
	root := t.TempDir()
	options.LANAccessPath = filepath.Join(root, "system", "lan-access-enabled")
	options.DevicePasswordPath = filepath.Join(root, "system", "device-password")
	options.SessionSecretPath = filepath.Join(root, "system", "lan-session-secret")
	marker := filepath.Join(root, "synced")
	script := filepath.Join(root, "sync")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho run >>'"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	options.LANAccessSync = script
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	return server, marker
}

func callLANAccess(t *testing.T, server *Server, method, body string, usb bool) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1/api/security/lan-access", bytes.NewBufferString(body))
	req.RemoteAddr = "127.0.0.2:1234"
	req = req.WithContext(context.WithValue(req.Context(), usbIngressContextKey{}, usb))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	decoded := map[string]any{}
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded
}

func TestLANBoardIDRequiresTrustedSetup(t *testing.T) {
	s, _ := newLANAccessServer(t)
	authority, err := localtls.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.authority = authority
	_, status := callLANAccess(t, s, http.MethodPut, `{"enabled":true}`, true)
	if status["board_id"] != nil {
		t.Fatal("missing password")
	}
	_, status = callLANAccess(t, s, http.MethodPut, `{"password":"correct horse"}`, true)
	if status["board_id"] != authority.DiscoveryID() {
		t.Fatalf("USB setup: %v", status)
	}
	_, status = callLANAccess(t, s, http.MethodGet, "", false)
	if status["board_id"] != nil {
		t.Fatal("untrusted setup")
	}
	_, status = callLANAccess(t, s, http.MethodPut, `{"enabled":false}`, true)
	if status["board_id"] != nil {
		t.Fatal("LAN disabled")
	}
}

func TestLANAccessStatusDefaultsOff(t *testing.T) {
	server, _ := newLANAccessServer(t)
	code, body := callLANAccess(t, server, http.MethodGet, "", false)
	if code != http.StatusOK || body["enabled"] != false || body["password_set"] != false || body["via_usb"] != false {
		t.Fatalf("status: %d %v", code, body)
	}
	_, body = callLANAccess(t, server, http.MethodGet, "", true)
	if body["via_usb"] != true {
		t.Fatalf("USB status: %v", body)
	}
}

func TestLANAccessStatusListsAddresses(t *testing.T) {
	server, _ := newLANAccessServer(t)
	_, body := callLANAccess(t, server, http.MethodGet, "", true)
	if _, ok := body["addresses"].([]any); !ok {
		t.Fatalf("addresses must be a list even when there are none: %v", body)
	}
}

func TestLANInterfaceSelection(t *testing.T) {
	running := net.FlagUp | net.FlagRunning | net.FlagBroadcast
	for _, test := range []struct {
		name  string
		flags net.Flags
		want  bool
	}{
		{"wlan0", running, true},
		{"eth0", running, true},
		{"usb0", running, false},
		{"lo", running | net.FlagLoopback, false},
		{"tailscale0", running | net.FlagPointToPoint, false},
		{"wlan0", net.FlagUp, false},
		{"eth0", net.FlagRunning, false},
	} {
		if got := isLANInterface(net.Interface{Name: test.name, Flags: test.flags}, "usb0"); got != test.want {
			t.Errorf("%s (%v) = %v, want %v", test.name, test.flags, got, test.want)
		}
	}
}

func TestLANIPv4KeepsReachableAddresses(t *testing.T) {
	var addresses []net.Addr
	for _, cidr := range []string{"192.168.1.23/24", "169.254.3.4/16", "fe80::1/64", "2001:db8::1/64", "10.0.0.5/8"} {
		ip, network, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		addresses = append(addresses, &net.IPNet{IP: ip, Mask: network.Mask})
	}
	got := lanIPv4("wlan0", addresses)
	want := []lanAddress{{"wlan0", "192.168.1.23"}, {"wlan0", "10.0.0.5"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// With a guard, only admitted requests reach the handler; without one, the
// handler itself admits USB requests only.
func TestLANAccessChangesNeedAnAdmittedClient(t *testing.T) {
	server, marker := newLANAccessServer(t)
	code, _ := callLANAccess(t, server, http.MethodPut, `{"enabled":true,"password":"correct horse"}`, false)
	if code != http.StatusForbidden {
		t.Fatalf("non-USB update without the guard: %d", code)
	}
	if server.lanAccess.Enabled() || server.lanAccess.PasswordSet() {
		t.Fatal("state changed from a refused request")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("login sync ran for a refused request")
	}
	if code, _ := callClearPassword(t, server, `{}`, false); code != http.StatusForbidden {
		t.Fatalf("non-USB clear without the guard: %d", code)
	}
}

func TestLANAccessSwitchAndPasswordAreIndependent(t *testing.T) {
	server, marker := newLANAccessServer(t)

	code, body := callLANAccess(t, server, http.MethodPut, `{"enabled":true}`, true)
	if code != http.StatusOK || body["enabled"] != true || body["password_set"] != false {
		t.Fatalf("enable without a password: %d %v", code, body)
	}
	code, _ = callLANAccess(t, server, http.MethodPut, `{"password":"12345"}`, true)
	if code != http.StatusBadRequest || server.lanAccess.PasswordSet() {
		t.Fatalf("five-character password: %d", code)
	}
	code, body = callLANAccess(t, server, http.MethodPut, `{"password":"aicolink"}`, true)
	if code != http.StatusOK || body["enabled"] != true || body["password_set"] != true || body["system_synced"] != true {
		t.Fatalf("set password: %d %v", code, body)
	}
	code, body = callLANAccess(t, server, http.MethodPut, `{"enabled":false}`, true)
	if code != http.StatusOK || body["enabled"] != false || body["password_set"] != true {
		t.Fatalf("disable: %d %v", code, body)
	}
	// Every change is applied to SSH, not only password changes.
	runs, _ := os.ReadFile(marker)
	if got := bytes.Count(runs, []byte("run")); got != 3 {
		t.Fatalf("system sync ran %d times; want once per change", got)
	}
}

// Holding the USB cable allows recovery without the forgotten password and
// leaves LAN access alone.
func TestUSBClearPasswordNeedsNoCurrentPasswordAndKeepsSwitch(t *testing.T) {
	server, marker := newLANAccessServer(t)
	if code, _ := callLANAccess(t, server, http.MethodPut, `{"enabled":true,"password":"aicolink"}`, true); code != http.StatusOK {
		t.Fatalf("setup: %d", code)
	}
	_ = os.Remove(marker)
	code, body := callClearPassword(t, server, `{}`, true)
	if code != http.StatusOK || body["enabled"] != true || body["password_set"] != false || body["system_synced"] != true {
		t.Fatalf("clear: %d %v", code, body)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("clearing was not applied to SSH and the login account")
	}
}

// Wrong current passwords count against the same lockout as sign-in, so a
// session cannot be used to guess the password.
func TestCurrentPasswordGuessesAreThrottled(t *testing.T) {
	server := newGuardedServer(t)
	if err := server.lanAccess.SetPassword("aicolink"); err != nil {
		t.Fatal(err)
	}
	if err := server.lanAccess.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	token, _, err := server.lanAccess.IssueToken(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	code := 0
	for i := 0; i < 10 && code != http.StatusTooManyRequests; i++ {
		code = guardedCall(server, http.MethodDelete, "/api/security/password", `{"current_password":"wrong"}`, token, false, nil).Code
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("repeated wrong current passwords were never throttled: %d", code)
	}
	response := guardedCall(server, http.MethodDelete, "/api/security/password", `{"current_password":"aicolink"}`, token, false, nil)
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" || !server.lanAccess.PasswordSet() {
		t.Fatalf("the right password must also wait out the lockout: %d", response.Code)
	}
}

func callClearPassword(t *testing.T, server *Server, body string, usb bool) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1/api/security/password", bytes.NewBufferString(body))
	req.RemoteAddr = "127.0.0.2:1234"
	req = req.WithContext(context.WithValue(req.Context(), usbIngressContextKey{}, usb))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, req)
	decoded := map[string]any{}
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded
}

func TestLANAccessReportsLoginSyncFailure(t *testing.T) {
	server, _ := newLANAccessServer(t)
	server.options.LANAccessSync = "/bin/false"
	code, body := callLANAccess(t, server, http.MethodPut, `{"password":"correct horse"}`, true)
	if code != http.StatusOK || body["system_synced"] != false || body["password_set"] != true {
		t.Fatalf("sync failure: %d %v", code, body)
	}
}

func newGuardedServer(t *testing.T) *Server {
	t.Helper()
	options := testOptions(t)
	root := t.TempDir()
	options.LANGuard = true
	options.USBAddress = "192.168.42.1"
	options.USBSubnet = "192.168.42.0/24"
	options.LANAccessPath = filepath.Join(root, "lan-access-enabled")
	options.DevicePasswordPath = filepath.Join(root, "device-password")
	options.SessionSecretPath = filepath.Join(root, "lan-session-secret")
	options.LANAccessSync = ""
	server, err := NewServer(options)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func guardedCall(server *Server, method, path, body, bearer string, usb bool, headers map[string]string) *httptest.ResponseRecorder {
	host, remote := "192.168.50.76", "192.168.50.20:5000"
	if usb {
		host, remote = "192.168.42.1", "192.168.42.100:5000"
	}
	req := httptest.NewRequest(method, "http://"+host+path, bytes.NewBufferString(body))
	req.RemoteAddr = remote
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	ctx := context.WithValue(lanaccessContext(req, usb), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(host), Port: 80})
	response := httptest.NewRecorder()
	server.http.Handler.ServeHTTP(response, req.WithContext(ctx))
	return response
}

func TestLANGuardGatesConfigWeb(t *testing.T) {
	server := newGuardedServer(t)
	const api = "/api/security/lan-access"
	if response := guardedCall(server, http.MethodGet, api, "", "", false, nil); response.Code != http.StatusForbidden {
		t.Fatalf("LAN request while off: %d", response.Code)
	}
	if response := guardedCall(server, http.MethodGet, api, "", "", false, map[string]string{"Accept": "text/html"}); response.Code != http.StatusForbidden || !bytes.Contains(response.Body.Bytes(), []byte("<html")) {
		t.Fatalf("browser request while off: %d %q", response.Code, response.Body.String())
	}
	// No password: USB clients need no credentials and can set one.
	if response := guardedCall(server, http.MethodPut, api, `{"password":"aicolink","enabled":true}`, "", true, nil); response.Code != http.StatusOK {
		t.Fatalf("USB update without a password: %d %s", response.Code, response.Body.String())
	}
	// With a password, USB clients need a session too; the app pairs.
	if response := guardedCall(server, http.MethodGet, api, "", "", true, nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("USB request without a session: %d", response.Code)
	}
	if response := guardedCall(server, http.MethodGet, api, "", "", false, nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("LAN request without a session: %d", response.Code)
	}
	tokenFrom := func(response *httptest.ResponseRecorder) string {
		var body struct {
			Token string `json:"token"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Token == "" {
			t.Fatalf("no token: %d %s", response.Code, response.Body.String())
		}
		return body.Token
	}
	paired := tokenFrom(guardedCall(server, http.MethodPost, "/api/auth/pair", "", "", true, nil))
	signedIn := tokenFrom(guardedCall(server, http.MethodPost, "/api/auth/login", `{"password":"aicolink"}`, "", false, nil))

	// The paired app reaches the settings over the LAN as well.
	if response := guardedCall(server, http.MethodGet, api, "", paired, false, nil); response.Code != http.StatusOK {
		t.Fatalf("paired token over the LAN: %d", response.Code)
	}
	// A paired token over Wi-Fi still needs the current password; the
	// recovery exception depends on the current USB connection.
	for name, bearer := range map[string]string{"signed in": signedIn, "paired": paired} {
		for _, call := range []struct{ method, path, body string }{
			{http.MethodPut, api, `{"password":"another"}`},
			{http.MethodDelete, "/api/security/password", `{}`},
		} {
			if response := guardedCall(server, call.method, call.path, call.body, bearer, false, nil); response.Code != http.StatusForbidden {
				t.Fatalf("%s LAN %s without the current password: %d", name, call.method, response.Code)
			}
		}
	}
	if !server.lanAccess.CheckPassword("aicolink") {
		t.Fatal("password changed without the current one")
	}
	if response := guardedCall(server, http.MethodPut, api, `{"password":"another","current_password":"aicolink"}`, signedIn, false, nil); response.Code != http.StatusOK {
		t.Fatalf("LAN password change with the current password: %d %s", response.Code, response.Body.String())
	}
	// That signed everyone out, the app included; it pairs again.
	if response := guardedCall(server, http.MethodGet, api, "", paired, true, nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("paired token after a password change: %d", response.Code)
	}
	paired = tokenFrom(guardedCall(server, http.MethodPost, "/api/auth/pair", "", "", true, nil))
	// USB recovery still rejects requests made on behalf of another site.
	for _, call := range []struct{ method, path, body string }{
		{http.MethodPut, api, `{"password":"recovered"}`},
		{http.MethodDelete, "/api/security/password", `{}`},
	} {
		if response := guardedCall(server, call.method, call.path, call.body, paired, true, map[string]string{"Origin": "https://evil.example"}); response.Code != http.StatusForbidden {
			t.Fatalf("cross-origin USB %s: %d", call.method, response.Code)
		}
	}
	if response := guardedCall(server, http.MethodPut, api, `{"password":"recovered"}`, paired, true, nil); response.Code != http.StatusOK || !server.lanAccess.CheckPassword("recovered") {
		t.Fatalf("USB password change without the current password: %d %s", response.Code, response.Body.String())
	}
	if response := guardedCall(server, http.MethodGet, api, "", paired, true, nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("paired token after USB password recovery: %d", response.Code)
	}
	paired = tokenFrom(guardedCall(server, http.MethodPost, "/api/auth/pair", "", "", true, nil))
	if response := guardedCall(server, http.MethodDelete, "/api/security/password", `{}`, paired, true, nil); response.Code != http.StatusOK {
		t.Fatalf("clear from the paired app: %d %s", response.Code, response.Body.String())
	}
	if server.lanAccess.PasswordSet() || !server.lanAccess.Enabled() {
		t.Fatal("clearing must remove the password and keep LAN access on")
	}
	if response := guardedCall(server, http.MethodGet, api, "", "", false, nil); response.Code != http.StatusOK {
		t.Fatalf("LAN request after clearing: %d", response.Code)
	}
	// Admitted without a password is not ownership: a LAN client cannot claim
	// the board by setting the first password, flip the switch, or mint MCP
	// tokens that would outlive a later password.
	for _, call := range []struct{ method, path, body string }{
		{http.MethodPut, api, `{"password":"intruder"}`},
		{http.MethodPut, api, `{"enabled":false}`},
		{http.MethodPost, "/api/security/mcp-tokens", `{"name":"x"}`},
	} {
		if response := guardedCall(server, call.method, call.path, call.body, "", false, nil); response.Code != http.StatusForbidden {
			t.Fatalf("LAN %s %s without a password: %d", call.method, call.path, response.Code)
		}
	}
	if server.lanAccess.PasswordSet() || !server.lanAccess.Enabled() {
		t.Fatal("a LAN client changed ownership settings without a password")
	}
}

// lanaccessContext reproduces what the listeners' ConnContext records.
func lanaccessContext(req *http.Request, usb bool) context.Context {
	return configHTTPServer("", nil, usb).ConnContext(req.Context(), nil)
}

func TestLANAccessSyncSurvivesClientDisconnect(t *testing.T) {
	server, marker := newLANAccessServer(t)
	script := filepath.Join(t.TempDir(), "slow-sync")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 0.3\necho run >>'"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	server.options.LANAccessSync = script
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client is already gone when the helper starts
	if err := server.syncLANAccess(ctx); err != nil {
		t.Fatalf("sync after client disconnect: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("helper was stopped by the caller's cancellation")
	}
}
