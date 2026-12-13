package usbgadget

import (
	"os"
	"path/filepath"
	"strings"
)

// ReadConnectionState reports a USB host on any controller. A disconnect
// requires an explicit "not attached" from every controller.
func ReadConnectionState() (connected, known bool) {
	controllers, err := filepath.Glob("/sys/class/udc/*/state")
	if err != nil || len(controllers) == 0 {
		return false, false
	}
	allDetached := true
	for _, path := range controllers {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			allDetached = false
			continue
		}
		connected, stateKnown := udcStateConnected(string(data))
		if !stateKnown {
			allDetached = false
		}
		if connected {
			return true, true
		}
	}
	return false, allDetached
}

func udcStateConnected(state string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "attached", "powered", "reconnecting", "unauthenticated", "default", "addressed", "configured", "suspended":
		return true, true
	case "not attached":
		return false, true
	default:
		return false, false
	}
}
