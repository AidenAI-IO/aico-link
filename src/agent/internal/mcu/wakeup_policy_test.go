package mcu

import (
	"context"
	"testing"

	"aico-agent/internal/wakeup"
)

func TestSuspendRequiresWakeupPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, mode  string
		mask, reply byte
		want        string
	}{
		{"apply new mode", wakeup.Keyword, 2, Success, "OK"},
		{"keyword unavailable", wakeup.Keyword, 2, Denied, "DENIED"},
		{"legacy default", wakeup.Both, 3, Invalid, "OK"},
		{"legacy cannot enforce single source", wakeup.DoubleTap, 1, Invalid, "UNSUPPORTED"},
		{"invalid mode", "none", 0, Success, "INVALID_ARGUMENT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRequester{}
			s := runningService(t, f)
			s.wakeupMode = func() (string, error) { return tc.mode, nil }
			var confirmed bool
			f.onRequest = func(cmd byte) {
				switch cmd {
				case SetWakeupMode:
					if len(f.last.Payload) != 1 || f.last.Payload[0] != tc.mask {
						t.Fatalf("unexpected wakeup payload: %x", f.last.Payload)
					}
					confirmed = true
					f.reply = []byte{tc.reply}
				case SuspendPrepare:
					if !confirmed || tc.want != "OK" {
						t.Fatal("requested suspend without wakeup policy")
					}
					f.reply = []byte{Success}
				default:
					t.Fatalf("unexpected command %x", cmd)
				}
			}
			r := s.Handle(context.Background(), Request{Op: "suspend_prepare"})
			if r.Status != tc.want || confirmed != (tc.mask != 0) || s.resumePending != (tc.want == "OK") {
				t.Fatalf("prepare result: %+v, wakeup write=%t, resumePending=%t", r, confirmed, s.resumePending)
			}
		})
	}
}
