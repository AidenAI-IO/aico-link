package agent

import (
	"context"
	"fmt"
	"time"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/ble"
)

func newBLEDevice(socket string, id byte) *mnk.HIDDevice {
	return mnk.NewHIDReportDevice(fmt.Sprintf("ble:report/%d", id), id == ble.TouchscreenReport, func(data []byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		defer cancel()
		if err := ble.RequestHID(ctx, socket, id, data); err != nil {
			return &mnk.Error{Kind: mnk.ErrHIDDisconnected, Err: err}
		}
		return nil
	})
}

func newBLEPointer(mode string) *mnk.HIDDevice {
	id := ble.TouchpadReport
	switch mode {
	case "absolute":
		id = ble.MouseReport
	case "touchscreen":
		id = ble.TouchscreenReport
	}
	return newBLEDevice(configuredBLEServiceSocketPath(), id)
}
