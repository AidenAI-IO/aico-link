package ble

import (
	"context"
	"fmt"
)

const (
	MouseReport       byte = 3
	TouchscreenReport byte = 4
	KeyboardReport    byte = 1
	ConsumerReport    byte = 2
	TouchpadReport    byte = 5
)

func RequestHID(ctx context.Context, socket string, id byte, data []byte) error {
	return request(ctx, socket, map[string]any{"op": "hid_report", "report_id": id, "report": data}, &struct{}{})
}

type hidBackend interface {
	notifyHID(id byte, value []byte) error
}

// HOGP identifies a report through its Report Reference descriptor.
// Only the USB touchpad has an in-band ID, which must not be sent twice.
func (s *Service) sendHID(id byte, data []byte) error {
	if !s.hidEnabled {
		return fmt.Errorf("%w: BLE HID disabled", ErrBluetoothUnavailable)
	}
	switch {
	case id == KeyboardReport && len(data) == 8:
	case id == ConsumerReport && len(data) == 2:
	case id == MouseReport && len(data) == 6:
	case id == TouchscreenReport && len(data) == 13:
	case id == TouchscreenReport && len(data) == 6:
		full := make([]byte, 13)
		copy(full, data)
		full[7] = 2
		full[12] = data[0] & 1
		data = full
	case id == TouchpadReport && len(data) == 12 && data[0] == TouchpadReport:
		data = data[1:]
	default:
		return fmt.Errorf("invalid HID report ID %d or length %d", id, len(data))
	}
	s.backendMu.RLock()
	backend, ok := s.backend.(hidBackend)
	s.backendMu.RUnlock()
	if !ok {
		return ErrBluetoothUnavailable
	}
	return backend.notifyHID(id, data)
}
