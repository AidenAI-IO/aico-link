package mcu

import (
	"log"
	"time"

	"aico-agent/internal/usbgadget"
)

// MonitorUSBCharging runs once per UART connection. Never carry a confirmed
// setting (or a legacy MCU's rejection) over to a new link.
func (s *Service) MonitorUSBCharging(link *Link) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var policy chargingPolicy
	for !policy.unsupported {
		select {
		case <-s.ctx.Done():
			return
		case <-link.done:
			return
		case <-ticker.C:
			connected, known := usbgadget.ReadConnectionState()
			policy.update(s, time.Now(), connected, known)
		}
	}
}

type chargingPolicy struct {
	detachedSince time.Time
	nextAttempt   time.Time
	enabled       bool
	confirmed     bool
	unsupported   bool
}

func (p *chargingPolicy) update(s *Service, now time.Time, connected, known bool) {
	// Do not queue a policy write behind SUSPEND_PREPARE or race RESUME.
	if !known || !s.suspendMu.TryLock() {
		p.detachedSince = time.Time{}
		return
	}
	defer s.suspendMu.Unlock()
	s.mu.Lock()
	ready := s.state == Ready && s.link != nil
	s.mu.Unlock()
	if !ready || s.resumePending {
		p.detachedSince = time.Time{}
		return
	}

	// A gadget profile change briefly drops the UDC. Disable immediately on
	// attachment, but require continuous evidence before allowing charging.
	if connected {
		p.detachedSince = time.Time{}
	} else {
		if p.detachedSince.IsZero() {
			p.detachedSince = now
		}
		if now.Sub(p.detachedSince) < 3*time.Second {
			return
		}
	}
	enable := !connected
	if p.enabled == enable && (now.Before(p.nextAttempt) || (enable && p.confirmed)) {
		return
	}

	var value byte
	if enable {
		value = 1
	}
	r := s.execute(s.ctx, SetCharging, []byte{value}, true)
	changed := !p.confirmed || p.enabled != enable
	p.enabled = enable
	p.confirmed = r.Status == "OK"
	if p.confirmed {
		if changed {
			log.Printf("MCU SET_CHARGING confirmed: enabled=%t", enable)
		}
		// An MCU reset restores charging without necessarily closing the RV UART.
		p.nextAttempt = now.Add(30 * time.Second)
		return
	}
	if r.MCUStatus != nil && (*r.MCUStatus == Invalid || *r.MCUStatus == Denied) {
		log.Printf("MCU SET_CHARGING unavailable: %s; stopping USB charging control for this link", r.Status)
		p.unsupported = true
		return
	}
	// A lost reply may hide an applied write. Retry with a fresh sequence,
	// bypassing the delay if USB changes to the opposite target meanwhile.
	log.Printf("MCU SET_CHARGING enabled=%t failed: %s; retrying", enable, r.Status)
	p.nextAttempt = now.Add(5 * time.Second)
}
