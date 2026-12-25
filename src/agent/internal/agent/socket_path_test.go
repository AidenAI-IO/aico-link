package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// testSocketPath reserves a private directory but leaves the socket unbound.
// t.TempDir includes the test name, which can exceed the Unix socket path limit.
func testSocketPath(t *testing.T) string {
	t.Helper()
	base := os.TempDir()
	// Leave room for the random suffix and terminator in macOS's 104-byte sun_path.
	if len(filepath.Join(base, "uds-0000000000", "s")) >= 104 {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "uds-")
	if err != nil {
		t.Fatalf("create test socket directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove test socket directory: %v", err)
		}
	})
	return filepath.Join(dir, "s")
}
