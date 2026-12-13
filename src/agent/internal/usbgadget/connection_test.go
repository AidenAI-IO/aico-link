package usbgadget

import "testing"

func TestUDCStateConnected(t *testing.T) {
	for _, state := range []string{"attached", "powered", "reconnecting", "unauthenticated", "default", "addressed", "configured", "suspended", " configured\n"} {
		connected, known := udcStateConnected(state)
		if !known || !connected {
			t.Errorf("state %q = connected:%t known:%t, want true,true", state, connected, known)
		}
	}
	if connected, known := udcStateConnected("not attached"); !known || connected {
		t.Errorf("not attached = connected:%t known:%t, want false,true", connected, known)
	}
	if connected, known := udcStateConnected(""); known || connected {
		t.Errorf("empty state = connected:%t known:%t, want false,false", connected, known)
	}
}
