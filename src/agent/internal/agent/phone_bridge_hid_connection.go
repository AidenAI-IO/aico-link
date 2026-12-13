package agent

import "time"

const phoneBridgeHIDConnectionPollInterval = 500 * time.Millisecond

func (pb *PhoneBridge) ensureHIDConnectionMonitor() {
	if pb == nil || !pb.hidMonitorEnabled {
		return
	}
	pb.hidMonitorMu.Lock()
	if pb.hidMonitorRunning {
		pb.hidMonitorMu.Unlock()
		return
	}
	stop := pb.hidMonitorStop
	if stop == nil {
		stop = make(chan struct{})
		pb.hidMonitorStop = stop
	}
	select {
	case <-stop:
		pb.hidMonitorMu.Unlock()
		return
	default:
	}
	// The UDC may not be readable yet. Both callers refresh immediately;
	// keep polling even if that first reading is unknown.
	pb.hidMonitorRunning = true
	pb.hidMonitorMu.Unlock()

	go func(stop <-chan struct{}) {
		ticker := time.NewTicker(phoneBridgeHIDConnectionPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				pb.hidMonitorMu.Lock()
				pb.hidMonitorRunning = false
				pb.hidMonitorMu.Unlock()
				return
			case <-ticker.C:
				pb.mu.Lock()
				beforeID := pb.hidConnectionID
				beforeKnown := pb.hidConnectionKnown
				pb.mu.Unlock()
				pb.refreshHIDConnectionNow()
				pb.mu.Lock()
				// Even unknown -> detached changes the screen cache scope.
				changed := beforeID != pb.hidConnectionID || beforeKnown != pb.hidConnectionKnown
				pb.mu.Unlock()
				if changed {
					pb.notifyEnvironmentObserver()
				}
			}
		}
	}(stop)
}
