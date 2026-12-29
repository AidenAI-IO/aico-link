package mcu

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestUSBChargingPolicy(t *testing.T) {
	f := &fakeRequester{reply: []byte{Success}}
	s := runningService(t, f)
	var policy chargingPolicy
	now := time.Now()
	step := func(seconds int, connected, known bool, want ...byte) {
		t.Helper()
		before := f.calls
		policy.update(s, now.Add(time.Duration(seconds)*time.Second), connected, known)
		if len(want) == 0 {
			if f.calls != before {
				t.Fatalf("at %ds unexpected request: %+v", seconds, f.last)
			}
			return
		}
		if f.calls != before+1 || f.last.Command != SetCharging || !bytes.Equal(f.last.Payload, want) {
			t.Fatalf("at %ds want SET_CHARGING %x, got %d requests, last %+v", seconds, want, f.calls-before, f.last)
		}
	}
	step(0, false, false)
	if s.State().ChargingSupported {
		t.Fatal("charging capability inferred without a reply")
	}
	step(1, true, true, 0) // already connected on startup
	if !s.State().ChargingSupported {
		t.Fatal("confirmed charging capability missing")
	}
	step(2, false, true)
	step(3, true, true) // brief gadget rebind
	step(4, false, true)
	step(6, false, false) // unknown breaks the detach interval
	step(7, false, true)
	step(9, false, true)
	step(10, false, true, 1)
	step(12, false, true)
	step(13, true, true, 0)
	step(43, true, true, 0) // cover MCU reset with an open UART

	policy = chargingPolicy{} // new UART link must restore even the default setting
	step(44, false, true)
	step(47, false, true, 1)
	f.failure = context.DeadlineExceeded
	step(48, true, true, 0)
	step(49, false, true)
	f.failure = nil
	step(52, false, true, 1) // the timed-out disable might have executed
	s.Detach()
	if s.State().ChargingSupported {
		t.Fatal("charging capability survived UART disconnect")
	}
}

func TestUSBChargingResponses(t *testing.T) {
	for _, tc := range []struct {
		reply       []byte
		unsupported bool
	}{
		{[]byte{Invalid}, true}, {[]byte{Denied}, true},
		{[]byte{NotReady}, false}, {[]byte{Busy}, false},
		{[]byte{InternalError}, false}, {[]byte{Success, 1}, false},
	} {
		f := &fakeRequester{reply: tc.reply}
		s := runningService(t, f)
		var policy chargingPolicy
		now := time.Now()
		policy.update(s, now, true, true)
		if policy.unsupported != tc.unsupported || policy.confirmed || s.State().ChargingSupported {
			t.Fatalf("reply %v: %+v", tc.reply, policy)
		}
		if !tc.unsupported {
			f.reply = []byte{Success}
			policy.update(s, now.Add(time.Second), true, true)
			policy.update(s, now.Add(5*time.Second), true, true)
			if f.calls != 2 || !policy.confirmed {
				t.Fatalf("reply %v: expected one successful retry, got %d calls", tc.reply, f.calls)
			}
		}
	}
}

func TestUSBChargingWaitsForResume(t *testing.T) {
	f := &fakeRequester{reply: []byte{Success}}
	s := runningService(t, f)
	var policy chargingPolicy
	if r := s.Handle(context.Background(), Request{Op: "suspend_prepare"}); r.Status != "OK" {
		t.Fatal(r)
	}
	policy.update(s, time.Now(), true, true)
	s.HandleEvent(Frame{Type: EVENT, Command: Wakeup, Payload: []byte{6, 0, 0, 0}})
	policy.update(s, time.Now(), true, true)
	if f.calls != 1 {
		t.Fatal("charging command preceded SUSPEND_RESUME")
	}
	if r := s.Handle(context.Background(), Request{Op: "suspend_resume"}); r.Status != "OK" {
		t.Fatal(r)
	}
	policy.update(s, time.Now(), true, true)
	if f.calls != 3 || f.last.Command != SetCharging {
		t.Fatal("charging policy did not resume")
	}
}
