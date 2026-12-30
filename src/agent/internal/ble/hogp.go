package ble

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

const hidServicePath = applicationPath + "/service1"

func shortUUID(id uint16) string {
	return fmt.Sprintf("0000%04x-0000-1000-8000-00805f9b34fb", id)
}

// Advertise only the configured host's digitizer. Multiple pointer
// collections change how iOS classifies the bonded device.
var touchScreen = []byte{
	0xa4, 0x05, 0x0d, 0x09, 0x04, 0xa1, 0x01, 0x85, 0x04, 0x09, 0x22, 0xa1,
	0x02, 0x05, 0x0d, 0x09, 0x42, 0x09, 0x32, 0x15, 0x00, 0x25, 0x01, 0x75,
	0x01, 0x95, 0x02, 0x81, 0x02, 0x75, 0x06, 0x95, 0x01, 0x81, 0x03, 0x09,
	0x51, 0x75, 0x08, 0x95, 0x01, 0x15, 0x00, 0x25, 0x0f, 0x81, 0x02, 0x05,
	0x01, 0x09, 0x30, 0x09, 0x31, 0x16, 0x00, 0x00, 0x26, 0xff, 0x7f, 0x75,
	0x10, 0x95, 0x02, 0x81, 0x02, 0xc0, 0x05, 0x0d, 0x09, 0x22, 0xa1, 0x02,
	0x05, 0x0d, 0x09, 0x42, 0x09, 0x32, 0x15, 0x00, 0x25, 0x01, 0x75, 0x01,
	0x95, 0x02, 0x81, 0x02, 0x75, 0x06, 0x95, 0x01, 0x81, 0x03, 0x09, 0x51,
	0x75, 0x08, 0x95, 0x01, 0x15, 0x00, 0x25, 0x0f, 0x81, 0x02, 0x05, 0x01,
	0x09, 0x30, 0x09, 0x31, 0x16, 0x00, 0x00, 0x26, 0xff, 0x7f, 0x75, 0x10,
	0x95, 0x02, 0x81, 0x02, 0xc0, 0x05, 0x0d, 0x09, 0x54, 0x15, 0x00, 0x25,
	0x02, 0x75, 0x08, 0x95, 0x01, 0x81, 0x02, 0xc0, 0xb4,
}
var absoluteMouse = []byte{
	0xa4, 0x05, 0x01, 0x09, 0x02, 0xa1, 0x01, 0x85, 0x03, 0x09, 0x01, 0xa1,
	0x00, 0x05, 0x09, 0x19, 0x01, 0x29, 0x08, 0x15, 0x00, 0x25, 0x01, 0x95,
	0x08, 0x75, 0x01, 0x81, 0x02, 0x05, 0x01, 0x09, 0x30, 0x09, 0x31, 0x16,
	0x00, 0x00, 0x26, 0xff, 0x7f, 0x75, 0x10, 0x95, 0x02, 0x81, 0x02, 0x09,
	0x38, 0x15, 0x81, 0x25, 0x7f, 0x75, 0x08, 0x95, 0x01, 0x81, 0x06, 0xc0,
	0xc0, 0xb4,
}
var androidConsumer = []byte{
	0xa4, 0x05, 0x0c, 0x09, 0x01, 0xa1, 0x01, 0x85, 0x02, 0x15, 0x00, 0x26,
	0xff, 0x03, 0x1a, 0x00, 0x00, 0x2a, 0xff, 0x03, 0x75, 0x10, 0x95, 0x01,
	0x81, 0x00, 0xc0, 0xb4,
}

func NewBoardService(capacity int, device string) *Service {
	s := NewServiceWithHID(capacity, true)
	switch strings.ToLower(strings.TrimSpace(device)) {
	case "android":
		s.pointerReport = TouchscreenReport
	case "macos", "mac", "darwin", "windows", "win", "linux":
		s.pointerReport = MouseReport
	}
	return s
}

// Push/pop isolates the digitizer's physical units and report sizes.
var keyboardMap = []byte{
	// Boot keyboard
	0xa4, 0x05, 0x01, 0x09, 0x06, 0xa1, 0x01, 0x85, 0x01, 0x05, 0x07, 0x19,
	0xe0, 0x29, 0xe7, 0x15, 0x00, 0x25, 0x01, 0x75, 0x01, 0x95, 0x08, 0x81,
	0x02, 0x95, 0x01, 0x75, 0x08, 0x81, 0x01, 0x95, 0x06, 0x75, 0x08, 0x15,
	0x00, 0x25, 0x65, 0x05, 0x07, 0x19, 0x00, 0x29, 0x65, 0x81, 0x00, 0xc0,
	0xb4,
}
var mediaMap = []byte{
	0xa4, 0x05, 0x0c, 0x09, 0x01, 0xa1, 0x01, 0x85, 0x02, 0x15, 0x00, 0x25,
	0x01, 0x09, 0xe2, 0x09, 0xe9, 0x09, 0xea, 0x09, 0xcd, 0x09, 0xb7, 0x09,
	0xb5, 0x09, 0xb6, 0x09, 0xb4, 0x09, 0xb3, 0x09, 0x65, 0x09, 0x6f, 0x09,
	0x70, 0x75, 0x01, 0x95, 0x0c, 0x81, 0x02, 0x75, 0x01, 0x95, 0x04, 0x81,
	0x03, 0xc0, 0xb4,
}
var touchpadMap = []byte{
	0xa4, 0x05, 0x0d, 0x09, 0x05, 0xa1, 0x01, 0x85, 0x05, 0x95, 0x01, 0x25,
	0x01, 0x75, 0x01, 0x09, 0x57, 0xb1, 0x02, 0x26, 0xff, 0x7f, 0x75, 0x0f,
	0x09, 0xa1, 0xb1, 0x02, 0x27, 0xff, 0xff, 0x00, 0x00, 0x09, 0x56, 0x75,
	0x10, 0x95, 0x01, 0x81, 0x02, 0x05, 0x09, 0x25, 0x01, 0x19, 0x01, 0x29,
	0x01, 0x95, 0x02, 0x75, 0x01, 0x81, 0x02, 0x95, 0x06, 0x81, 0x01, 0x05,
	0x0d, 0x09, 0x22, 0xa1, 0x00, 0x09, 0x42, 0x09, 0x47, 0x75, 0x01, 0x95,
	0x02, 0x81, 0x02, 0x25, 0x05, 0x09, 0x38, 0x75, 0x06, 0x95, 0x01, 0x81,
	0x02, 0x05, 0x01, 0x46, 0x69, 0x05, 0x35, 0x00, 0x26, 0x7f, 0x07, 0x75,
	0x0c, 0x55, 0x0e, 0x65, 0x11, 0x09, 0x30, 0x81, 0x02, 0x46, 0x48, 0x03,
	0x26, 0x37, 0x04, 0x09, 0x31, 0x81, 0x02, 0xc0, 0x05, 0x0d, 0x09, 0x22,
	0xa1, 0x00, 0x25, 0x01, 0x09, 0x42, 0x09, 0x47, 0x75, 0x01, 0x95, 0x02,
	0x81, 0x02, 0x09, 0x38, 0x25, 0x05, 0x75, 0x06, 0x95, 0x01, 0x81, 0x02,
	0x05, 0x01, 0x46, 0x69, 0x05, 0x26, 0x7f, 0x07, 0x75, 0x0c, 0x09, 0x30,
	0x81, 0x02, 0x46, 0x48, 0x03, 0x26, 0x37, 0x04, 0x09, 0x31, 0x81, 0x02,
	0xc0, 0xc0, 0xb4,
}

// BlueZ broadcasts Value changes to subscribers, with no peer argument in
// StartNotify. Only send when exactly one connected, trusted bond exists.
type hidState struct {
	mu            sync.Mutex
	peer          dbus.ObjectPath
	devices       func() (managedObjects, error)
	peerChangedAt time.Time
	suspended     bool
	inputs        map[byte]*hidInput
}

type hidRead struct{ value []byte }

func (r *hidRead) ReadValue(options map[string]dbus.Variant) ([]byte, *dbus.Error) {
	return readValueAtOffset(r.value, options)
}

type hidInput struct {
	hidRead
	backend        *blueZBackend
	path           dbus.ObjectPath
	subscriptionMu sync.Mutex
	subscribers    map[dbus.ObjectPath]bool
}

func (r *hidInput) StartNotify() *dbus.Error { return r.subscribe(true) }
func (r *hidInput) StopNotify() *dbus.Error  { return r.subscribe(false) }

func (r *hidInput) subscribe(enabled bool) *dbus.Error {
	// BlueZ provides no device argument to StartNotify. Identify the sole
	// connected central now, even if the rescan worker still sees its predecessor.
	r.subscriptionMu.Lock()
	defer r.subscriptionMu.Unlock()
	b := r.backend
	var connected []dbus.ObjectPath
	var err error
	if enabled {
		var objects managedObjects
		objects, err = b.hid.devices()
		connected = connectedDevicePaths(objects)
	}
	b.hid.mu.Lock()
	defer b.hid.mu.Unlock()
	if enabled && (err != nil || len(connected) != 1 || connected[0] != b.hid.peer) {
		// Invalidate every earlier scan, even when input was already blocked.
		b.hid.peer = ""
		b.hid.peerChangedAt = time.Now()
		b.hid.suspended = false
	}
	var failure *dbus.Error
	switch {
	case !enabled:
		// BlueZ calls StopNotify only when the last CCC is disabled.
		clear(r.subscribers)
	case err != nil:
		failure = dbus.NewError("org.bluez.Error.Failed", nil)
	case len(connected) == 1:
		r.subscribers[connected[0]] = true
	default:
		// BlueZ 5.82 ignores StartNotify's return value and retains the
		// encrypted CCC. It suppresses repeated enables for the same central.
		// Record an additional enable only when exactly one new central can
		// account for it. No reports are allowed until a fresh scan finds
		// a single connected, trusted bond.
		var additional dbus.ObjectPath
		for _, path := range connected {
			if !r.subscribers[path] {
				if additional.IsValid() {
					additional = ""
					break
				}
				additional = path
			}
		}
		if additional.IsValid() {
			r.subscribers[additional] = true
		}
		failure = dbus.NewError("org.bluez.Error.NotAuthorized", nil)
	}
	b.updateHIDReadyLocked()
	b.requestRescan()
	return failure
}

type hidControl struct{ backend *blueZBackend }

func (c *hidControl) WriteValue(data []byte, options map[string]dbus.Variant) *dbus.Error {
	if len(data) != 1 || data[0] > 1 {
		return dbus.NewError("org.bluez.Error.InvalidArguments", nil)
	}
	b := c.backend
	b.hid.mu.Lock()
	defer b.hid.mu.Unlock()
	if !b.hid.peer.IsValid() || variantDevicePath(options) != b.hid.peer {
		return dbus.NewError("org.bluez.Error.NotAuthorized", nil)
	}
	b.hid.suspended = data[0] == 0
	b.updateHIDReadyLocked()
	return nil
}

func (b *blueZBackend) exportHID() error {
	b.hid.devices = b.getManagedObjects
	b.hid.inputs = make(map[byte]*hidInput)
	_, err := b.exportGattObject(hidServicePath, blueZGattServiceInterface, prop.Map{
		blueZGattServiceInterface: {
			"UUID":    {Value: shortUUID(0x1812), Emit: prop.EmitConst},
			"Primary": {Value: true, Emit: prop.EmitConst},
			"Handle":  {Value: uint16(0x0017), Writable: true, Emit: prop.EmitFalse},
		},
	}, &struct{}{})
	if err != nil {
		return err
	}
	// Report mode only. BlueZ creates the CCC for encrypted notifications.
	pointer, consumer, size := touchpadMap, mediaMap, 11
	switch b.service.pointerReport {
	case TouchscreenReport:
		pointer, consumer, size = touchScreen, androidConsumer, 13
	case MouseReport:
		pointer, size = absoluteMouse, 6
	}
	hidReportMap := bytes.Join([][]byte{keyboardMap, consumer, pointer}, nil)
	type characteristic struct {
		uuid     uint16
		id, kind byte
		value    []byte
	}
	specs := []characteristic{
		{0x2a4a, 0, 0, []byte{0x11, 0x01, 0, 2}}, // HID 1.11, normally connectable
		{0x2a4b, 0, 0, hidReportMap},
		{0x2a4c, 0, 0, nil}, // Control Point
		{0x2a4d, KeyboardReport, 1, make([]byte, 8)},
		{0x2a4d, ConsumerReport, 1, make([]byte, 2)},
		{0x2a4d, b.service.pointerReport, 1, make([]byte, size)},
	}
	if b.service.pointerReport == TouchpadReport {
		specs = append(specs, characteristic{0x2a4d, TouchpadReport, 3, []byte{1, 0}})
	}
	for index, spec := range specs {
		path := dbus.ObjectPath(fmt.Sprintf("%s/char%d", hidServicePath, index))
		var object any = &hidRead{spec.value}
		flags := []string{"encrypt-read"}
		if spec.uuid == 0x2a4c {
			object = &hidControl{b}
			flags = []string{"write-without-response", "encrypt-write"}
		}
		if spec.kind == 1 {
			r := &hidInput{hidRead: hidRead{spec.value}, backend: b, path: path, subscribers: make(map[dbus.ObjectPath]bool)}
			b.hid.inputs[spec.id] = r
			object = r
			flags = append(flags, "notify", "encrypt-notify")
		}
		props := prop.Map{blueZGattCharInterface: {
			"UUID":    {Value: shortUUID(spec.uuid), Emit: prop.EmitConst},
			"Service": {Value: hidServicePath, Emit: prop.EmitConst},
			"Flags":   {Value: flags, Emit: prop.EmitConst},
		}}
		if spec.kind == 1 {
			props[blueZGattCharInterface]["Value"] = &prop.Prop{Value: spec.value, Emit: prop.EmitTrue}
		}
		if _, err := b.exportGattObject(path, blueZGattCharInterface, props, object); err != nil {
			return err
		}
		if spec.kind == 0 {
			continue
		}
		_, err := b.exportGattObject(path+"/desc0", blueZGattDescriptorInterface, prop.Map{
			blueZGattDescriptorInterface: {
				"UUID":           {Value: shortUUID(0x2908), Emit: prop.EmitConst},
				"Characteristic": {Value: path, Emit: prop.EmitConst},
				"Flags":          {Value: []string{"encrypt-read"}, Emit: prop.EmitConst},
			},
		}, &hidRead{[]byte{spec.id, spec.kind}})
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *blueZBackend) updateHIDReadyLocked() {
	ready := b.hidAllowedLocked() &&
		b.hid.inputs[KeyboardReport].subscribers[b.hid.peer] &&
		b.hid.inputs[b.service.pointerReport].subscribers[b.hid.peer]
	b.service.status.update(func(s *RuntimeStatus) { s.HIDReady = ready })
}

func (b *blueZBackend) reconcileHID(objects managedObjects, trusted dbus.ObjectPath, bonds int, opened, scanStarted time.Time) error {
	if !b.service.hidEnabled {
		return nil
	}
	connected := connectedDevicePaths(objects)
	peer := dbus.ObjectPath("")
	if bonds == 1 && len(connected) == 1 && connected[0] == trusted &&
		variantBool(objects[trusted][blueZDeviceInterface], "Trusted") && b.connectionsEnabled() {
		peer = trusted
	}
	b.hid.mu.Lock()
	// StartNotify observed a different or ambiguous central after this
	// scan started. Its queued rescan will reconcile the newer snapshot.
	if b.hid.peerChangedAt.After(scanStarted) {
		b.hid.mu.Unlock()
		return nil
	}
	if b.hid.peer != peer {
		b.hid.suspended = false
	}
	b.hid.peer = peer
	// A bonded central retains its CCC across disconnects. A subscription
	// can also precede pairing completion or arrive during this rescan.
	for _, input := range b.hid.inputs {
		for path := range input.subscribers {
			device := objects[path][blueZDeviceInterface]
			if !variantBool(device, "Paired") && !variantBool(device, "Connected") {
				delete(input.subscribers, path)
			}
		}
	}
	b.hid.mu.Unlock()
	// System Bluetooth pairing has no companion Wake subscription.
	if peer.IsValid() && !opened.IsZero() {
		if _, err := b.closePairingWindowOpenedAt(opened); err != nil {
			return err
		}
	}
	b.hid.mu.Lock()
	b.updateHIDReadyLocked()
	b.hid.mu.Unlock()
	return nil
}

func (b *blueZBackend) hidAllowedLocked() bool {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	return b.connectionEnabled && !b.pairingOpen && !b.hid.suspended &&
		b.hid.peer.IsValid() && b.hid.peer == b.trustedDevice
}

func (b *blueZBackend) notifyHID(id byte, value []byte) error {
	b.hid.mu.Lock()
	defer b.hid.mu.Unlock()
	input := b.hid.inputs[id]
	if !b.hidAllowedLocked() || input == nil || !input.subscribers[b.hid.peer] {
		return fmt.Errorf("%w: BLE HID report %d requires a single trusted, subscribed phone", ErrBluetoothUnavailable, id)
	}
	// Send keystrokes only to BlueZ's unique bus owner. Never cache them
	// in a readable property or broadcast them to other local clients.
	body := []any{blueZGattCharInterface, map[string]dbus.Variant{"Value": dbus.MakeVariant(value)}, []string{}}
	return b.conn.Send(&dbus.Message{
		Type: dbus.TypeSignal,
		Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldDestination: dbus.MakeVariant(b.blueZOwner),
			dbus.FieldPath:        dbus.MakeVariant(input.path),
			dbus.FieldInterface:   dbus.MakeVariant(dbusPropertiesInterface),
			dbus.FieldMember:      dbus.MakeVariant("PropertiesChanged"),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(body...)),
		},
		Body: body,
	}, nil).Err
}
