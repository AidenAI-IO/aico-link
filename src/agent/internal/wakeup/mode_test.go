package wakeup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMigratesLegacyWakeupOptions(t *testing.T) {
	for _, tc := range []struct{ name, fields, want string }{
		{"default", "", Both},
		{"old double-tap only", "keyword_wakeup_enabled = false", DoubleTap},
		{"old keyword only", "tap_wakeup_enabled = false", Keyword},
		{"old both disabled", "tap_wakeup_enabled = false\nkeyword_wakeup_enabled = false", Both},
		{"selection wins", "tap_wakeup_enabled = false\nwakeup_mode = 'double_tap'", DoubleTap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent.toml")
			if err := os.WriteFile(path, []byte("[voice_settings.classic.runtime]\n"+tc.fields+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := Load(path); got != tc.want || err != nil {
				t.Fatalf("Load = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
