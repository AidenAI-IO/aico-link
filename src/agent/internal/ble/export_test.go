package ble

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// Keep the real UDS server, GATT exports and D-Bus wire encoding. Replace
// only the system bus and the BlueZ peer normally backed by a radio.
type hidTestBus struct{ bytes.Buffer }

func (*hidTestBus) Close() error { return nil }

const testPhone = dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_55")

func newTestHID(t *testing.T, enabled bool) (*blueZBackend, *hidTestBus) {
	t.Helper()
	return newTestHIDService(t, NewServiceWithHID(8, enabled))
}

func newTestHIDService(t *testing.T, service *Service) (*blueZBackend, *hidTestBus) {
	t.Helper()
	bus := new(hidTestBus)
	conn, err := dbus.NewConn(bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := newBlueZBackend(service, "Aico Link", 0)
	b.conn, b.blueZOwner, b.trustedDevice = conn, ":1.42", testPhone
	if err := b.exportObjects(); err != nil {
		t.Fatal(err)
	}
	b.hid.devices = func() (managedObjects, error) { return fakePhone(), nil }
	service.setBackend(b)
	return b, bus
}

func fakePhone() managedObjects {
	return managedObjects{testPhone: {blueZDeviceInterface: {
		"Paired": dbus.MakeVariant(true), "Trusted": dbus.MakeVariant(true), "Connected": dbus.MakeVariant(true),
	}}}
}

func StartTestHID(t *testing.T) (string, func() map[byte][][]byte) {
	t.Helper()
	b, bus := newTestHID(t, true)
	if err := b.reconcileHID(fakePhone(), testPhone, 1, time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	ids := make(map[dbus.ObjectPath]byte)
	for id, r := range b.hid.inputs {
		if err := r.StartNotify(); err != nil {
			t.Fatal(err)
		}
		ids[r.path] = id
	}
	dir, err := os.MkdirTemp("/tmp", "ble-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "ble.sock")
	server := NewUDSServer(socket, b.service)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return socket, func() map[byte][][]byte {
		b.hid.mu.Lock()
		defer b.hid.mu.Unlock()
		got := map[byte][][]byte{}
		for bus.Len() > 0 {
			msg, err := dbus.DecodeMessage(bus)
			if err != nil {
				t.Fatal(err)
			}
			id := ids[msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath)]
			if id == 0 || msg.Headers[dbus.FieldDestination].Value() != b.blueZOwner || msg.Headers[dbus.FieldMember].Value() != "PropertiesChanged" || msg.Body[0] != blueZGattCharInterface {
				t.Fatalf("unexpected D-Bus message %v", msg)
			}
			value := msg.Body[1].(map[string]dbus.Variant)["Value"].Value().([]byte)
			got[id] = append(got[id], value)
		}
		return got
	}
}
