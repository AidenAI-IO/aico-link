package mcu

import (
	"context"
	"log"
	"time"

	"aico-agent/internal/wakeup"
)

// UseWakeupConfig enables hardware wakeup policy. Call before serving requests.
func (s *Service) UseWakeupConfig(path string) {
	s.wakeupMode = func() (string, error) { return wakeup.Load(path) }
}

// MonitorWakeupMode applies saved changes even when the Agent is not running.
// Refresh an unchanged mode periodically because an MCU reset need not close UART.
func (s *Service) MonitorWakeupMode(link *Link) {
	if s.wakeupMode == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var previousMask byte
	var previousError string
	var nextAttempt time.Time
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-link.done:
			return
		case now := <-ticker.C:
			if !s.suspendMu.TryLock() {
				continue
			}
			s.mu.Lock()
			ready := s.link == link && s.state == Ready
			s.mu.Unlock()
			if ready && !s.resumePending {
				mask, err := s.configuredWakeupMask()
				if err == nil && (mask != previousMask || !now.Before(nextAttempt)) {
					err = setWakeupMode(s.ctx, link, mask)
					previousMask = mask
					nextAttempt = now.Add(30 * time.Second)
					if err != nil {
						nextAttempt = now.Add(5 * time.Second)
					}
				} else if err == nil {
					s.suspendMu.Unlock()
					continue
				}
				if err != nil && err.Error() != previousError {
					log.Printf("MCU wakeup mode not applied: %v", err)
				}
				if err != nil {
					previousError = err.Error()
				} else {
					previousError = ""
				}
			}
			s.suspendMu.Unlock()
		}
	}
}

func (s *Service) configuredWakeupMask() (byte, error) {
	mode, err := s.wakeupMode()
	if err != nil {
		return 0, err
	}
	return wakeup.Mask(mode)
}

func setWakeupMode(ctx context.Context, link Requester, mask byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	f, err := link.Request(ctx, SetWakeupMode, []byte{mask})
	if err != nil {
		return err
	}
	if len(f.Payload) != 1 || f.Payload[0] > Timeout {
		return &APIError{Status: "PROTOCOL_ERROR", Message: "invalid SET_WAKEUP_MODE response"}
	}
	switch status := f.Payload[0]; status {
	case Success:
		return nil
	case Invalid:
		// A pre-0x10 MCU always enables both sources. Never silently use it
		// for a single-source policy.
		both, _ := wakeup.Mask(wakeup.Both)
		if mask == both {
			return nil
		}
		return &APIError{Status: "UNSUPPORTED", Message: "update MCU firmware to select a single wakeup source", MCUStatus: &status}
	case Denied:
		return &APIError{Status: "DENIED", Message: "keyword-only wakeup requires a detected voice module", MCUStatus: &status}
	default:
		names := []string{"OK", "BUSY", "INVALID_ARGUMENT", "NOT_READY", "DENIED", "INTERNAL_ERROR", "TIMEOUT"}
		return &APIError{Status: names[status], Message: "MCU rejected SET_WAKEUP_MODE", MCUStatus: &status}
	}
}
