package configupdate

import (
	"os"
	"path/filepath"
	"testing"

	"aico-agent/internal/ota/gateway"
)

func TestServiceUpdateAppliesPatchWithoutCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	if err := os.WriteFile(path, []byte("[basic_settings.device.hid]\nkeyboard_layout = \"qwerty\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	result, err := NewService().Update(path, []byte(`{"config":{"hid":{"keyboard_layout":"azerty"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || !result.RebootRequired {
		t.Fatalf("result = %+v, want successful reboot-requiring update", result)
	}
	if len(result.ChangedPaths) != 1 || result.ChangedPaths[0] != "basic_settings.device.hid.keyboard_layout" {
		t.Fatalf("changed paths = %v", result.ChangedPaths)
	}
}

func TestServiceUpdateClassifiesInvalidRequest(t *testing.T) {
	_, err := NewService().Update(filepath.Join(t.TempDir(), "agent.toml"), []byte("not json"))
	if err == nil {
		t.Fatal("Update() error = nil")
	}
	if got := ErrorKind(err); got != ErrorKindInvalidRequest {
		t.Fatalf("ErrorKind() = %q, want %q", got, ErrorKindInvalidRequest)
	}
}

func TestOTAGatewaySavedForStandaloneUpdater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	if err := os.WriteFile(path, []byte("[advanced_settings.runtime.ota]\ngithub_proxy_url='https://old.example/'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ patch, want string }{
		{"", gateway.DefaultURL},
		{`{"config":{"ota":{"gateway_url":"https://mirror.example/aico/"}}}`, "https://mirror.example/aico"},
		{`{"config":{"ota":{"gateway_url":""}}}`, gateway.DefaultURL},
	} {
		if tc.patch != "" {
			if _, err := NewService().Update(path, []byte(tc.patch)); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := gateway.Load(path); err != nil || got != tc.want {
			t.Fatalf("gateway = %q, %v; want %q", got, err, tc.want)
		}
	}
}
