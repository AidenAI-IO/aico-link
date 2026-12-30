package ble

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestHIDProfileAndReportGuards(t *testing.T) {
	off, _ := newTestHID(t, false)
	key := make([]byte, 8)
	if len(off.hid.inputs) != 0 || off.service.sendHID(KeyboardReport, key) == nil {
		t.Fatal("default Wake profile enabled HID")
	}
	b, bus := newTestHID(t, true)
	objects, err := (&gattObjectManager{backend: b}).GetManagedObjects()
	if err != nil {
		t.Fatal(err)
	}
	if variantString(objects[hidServicePath][blueZGattServiceInterface], "UUID") != shortUUID(0x1812) || variantString(objects[wakeServicePath][blueZGattServiceInterface], "UUID") != WakeServiceUUID {
		t.Fatal("missing primary service")
	}
	if uuids := b.advProps.GetMust(blueZAdvertisementInterface, "ServiceUUIDs").([]string); !slices.Equal(uuids, []string{shortUUID(0x1812)}) {
		t.Fatal(uuids)
	}
	for _, r := range b.hid.inputs {
		flags := objects[r.path][blueZGattCharInterface]["Flags"].Value().([]string)
		if !slices.Contains(flags, "encrypt-read") || !slices.Contains(flags, "encrypt-notify") || variantString(objects[r.path+"/desc0"][blueZGattDescriptorInterface], "UUID") != shortUUID(0x2908) {
			t.Fatalf("unprotected or unidentified input %v", r.path)
		}
	}
	rescan := func(devices managedObjects, bonds int) {
		t.Helper()
		if err := b.reconcileHID(devices, testPhone, bonds, time.Time{}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	blocked := func(reason string) {
		t.Helper()
		if b.service.Status().HIDReady || b.service.sendHID(KeyboardReport, key) == nil || bus.Len() != 0 {
			t.Fatalf("HID permitted while %s", reason)
		}
	}
	rescan(fakePhone(), 1)
	blocked("unsubscribed")
	for _, r := range b.hid.inputs {
		r.StartNotify()
	}
	if !b.service.Status().HIDReady {
		t.Fatal("missing ready status")
	}
	for id, data := range map[byte][]byte{0: key, KeyboardReport: key[1:], ConsumerReport: key, TouchpadReport: make([]byte, 12)} {
		if b.service.sendHID(id, data) == nil {
			t.Fatalf("invalid report %d accepted", id)
		}
	}
	control := &hidControl{b}
	opts := map[string]dbus.Variant{"device": dbus.MakeVariant(testPhone)}
	if control.WriteValue([]byte{0}, nil) == nil || control.WriteValue([]byte{2}, opts) == nil || control.WriteValue([]byte{0}, opts) != nil {
		t.Fatal("control point validation failed")
	}
	blocked("suspended")
	if control.WriteValue([]byte{1}, opts) != nil || !b.service.Status().HIDReady {
		t.Fatal("failed to resume")
	}
	b.hid.inputs[KeyboardReport].StopNotify()
	blocked("subscription stopped")
	b.hid.inputs[KeyboardReport].StartNotify()
	offline := fakePhone()
	offline[testPhone][blueZDeviceInterface]["Connected"] = dbus.MakeVariant(false)
	rescan(offline, 1)
	blocked("bonded but offline")
	rescan(fakePhone(), 1)
	if !b.service.Status().HIDReady {
		t.Fatal("bonded reconnect lost CCC subscriptions")
	}
	rescan(fakePhone(), 2)
	blocked("multiple bonds")
	other := dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_66")
	devices := fakePhone()
	devices[other] = devices[testPhone]
	rescan(devices, 1)
	blocked("another device connected")
	devices = fakePhone()
	devices[testPhone][blueZDeviceInterface]["Trusted"] = dbus.MakeVariant(false)
	rescan(devices, 1)
	blocked("untrusted")
	rescan(nil, 0)
	blocked("disconnected")
	rescan(fakePhone(), 1)
	blocked("reconnected without subscription")
	b.hid.inputs[KeyboardReport].StartNotify()
	b.hid.inputs[TouchpadReport].StartNotify()
	b.pairingOpen = true
	if b.deviceAllowed(other) || b.service.sendHID(KeyboardReport, key) == nil {
		t.Fatal("pairing window allowed a second device or input")
	}
	b.pairingOpen = false
	key[2] = 4
	if err := b.service.sendHID(KeyboardReport, key); err != nil || bus.Len() == 0 {
		t.Fatalf("failed to reconnect: %v", err)
	}
	if val, err := b.hid.inputs[KeyboardReport].ReadValue(nil); err != nil || !bytes.Equal(val, make([]byte, 8)) {
		t.Fatal("key leaked through report read")
	}
}

func TestHIDReplacementBeforeRescan(t *testing.T) {
	for _, earlyPointer := range []bool{true, false} {
		b, _ := newTestHID(t, true)
		scan := func(objects managedObjects, peer dbus.ObjectPath, started time.Time) {
			t.Helper()
			b.trustedDevice = peer
			if err := b.reconcileHID(objects, peer, len(objects), time.Time{}, started); err != nil {
				t.Fatal(err)
			}
		}
		subscribe := func(id byte) {
			t.Helper()
			if err := b.hid.inputs[id].StartNotify(); err != nil {
				t.Fatal(err)
			}
		}
		scan(fakePhone(), testPhone, time.Now())
		subscribe(KeyboardReport)
		subscribe(TouchpadReport)
		stale := time.Now()
		const next = dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_66")
		replacement := managedObjects{next: fakePhone()[testPhone]}
		b.hid.devices = func() (managedObjects, error) { return replacement, nil }
		subscribe(KeyboardReport)
		if earlyPointer {
			subscribe(TouchpadReport)
		}
		if b.service.Status().HIDReady {
			t.Fatal("replacement subscription used for previous phone")
		}
		scan(nil, "", stale)
		scan(replacement, next, time.Now())
		if b.service.Status().HIDReady != earlyPointer {
			t.Fatal("wrong subscription owner after replacement")
		}
		if !earlyPointer {
			subscribe(TouchpadReport)
			if !b.service.Status().HIDReady {
				t.Fatal("replacement keyboard subscription lost")
			}
		}
	}
}

func TestHIDDirectReplacementBlocksStaleReports(t *testing.T) {
	b, bus := newTestHID(t, true)
	phones := fakePhone()
	b.hid.devices = func() (managedObjects, error) { return phones, nil }
	scan := func(peer dbus.ObjectPath) {
		t.Helper()
		b.trustedDevice = peer
		if err := b.reconcileHID(phones, peer, len(phones), time.Time{}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	scan(testPhone)
	for _, r := range b.hid.inputs {
		if err := r.StartNotify(); err != nil {
			t.Fatal(err)
		}
	}
	if !b.service.Status().HIDReady {
		t.Fatal("first phone not ready")
	}
	const next = dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_66")
	stale := time.Now()
	phones[next] = fakePhone()[testPhone]
	if err := b.hid.inputs[KeyboardReport].StartNotify(); err == nil {
		t.Fatal("accepted ambiguous subscription")
	}
	key := make([]byte, 8)
	if b.service.Status().HIDReady || b.service.sendHID(KeyboardReport, key) == nil || bus.Len() != 0 {
		t.Fatal("sent to ambiguous peers before rescan")
	}
	if err := b.reconcileHID(fakePhone(), testPhone, 1, time.Time{}, stale); err != nil {
		t.Fatal(err)
	}
	if b.service.Status().HIDReady {
		t.Fatal("older scan re-enabled the previous peer")
	}
	delete(phones, testPhone)
	scan(next)
	if b.service.Status().HIDReady || b.service.sendHID(TouchpadReport, []byte{TouchpadReport, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}) == nil || bus.Len() != 0 {
		t.Fatal("replacement inherited the previous phone's pointer subscription")
	}
	if err := b.hid.inputs[TouchpadReport].StartNotify(); err != nil || !b.service.Status().HIDReady {
		t.Fatal("replacement did not become ready")
	}
}

func TestHIDOverlappingSubscriptionsSurviveHandoff(t *testing.T) {
	b, bus := newTestHID(t, true)
	phones := fakePhone()
	b.hid.devices = func() (managedObjects, error) { return phones, nil }
	scan := func(objects managedObjects, peer dbus.ObjectPath, started time.Time) {
		t.Helper()
		b.trustedDevice = peer
		if err := b.reconcileHID(objects, peer, len(objects), time.Time{}, started); err != nil {
			t.Fatal(err)
		}
	}
	scan(phones, testPhone, time.Now())
	for _, id := range []byte{KeyboardReport, TouchpadReport} {
		if err := b.hid.inputs[id].StartNotify(); err != nil {
			t.Fatal(err)
		}
	}
	const next = dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_66")
	phones[next] = fakePhone()[testPhone]
	if b.hid.inputs[KeyboardReport].StartNotify() == nil {
		t.Fatal("accepted keyboard while two phones were connected")
	}
	stale := time.Now()
	if b.hid.inputs[TouchpadReport].StartNotify() == nil {
		t.Fatal("accepted pointer while two phones were connected")
	}
	key := make([]byte, 8)
	scan(fakePhone(), testPhone, stale)
	if b.service.Status().HIDReady || b.service.sendHID(KeyboardReport, key) == nil || bus.Len() != 0 {
		t.Fatal("scan between two ambiguous callbacks re-enabled input")
	}
	scan(phones, testPhone, time.Now())
	if b.service.Status().HIDReady {
		t.Fatal("two phones allowed")
	}
	delete(phones, testPhone)
	scan(phones, next, time.Now())
	if !b.service.Status().HIDReady || b.service.sendHID(KeyboardReport, key) != nil || bus.Len() == 0 {
		t.Fatal("sole replacement did not recover existing subscriptions")
	}
	pointer := make([]byte, 12)
	pointer[0] = TouchpadReport
	if err := b.service.sendHID(TouchpadReport, pointer); err != nil {
		t.Fatalf("replacement pointer blocked: %v", err)
	}
	b.hid.inputs[TouchpadReport].StopNotify()
	scan(phones, next, time.Now())
	if b.service.Status().HIDReady {
		t.Fatal("rescan restored an explicitly disabled subscription")
	}
}

func TestHIDAndroidScreen(t *testing.T) {
	b, bus := newTestHIDService(t, NewBoardService(8, "Android"))
	if b.hid.inputs[TouchscreenReport] == nil || b.hid.inputs[TouchpadReport] != nil {
		t.Fatal("wrong Android descriptor")
	}
	if err := b.reconcileHID(fakePhone(), testPhone, 1, time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, r := range b.hid.inputs {
		r.StartNotify()
	}
	if !b.service.Status().HIDReady {
		t.Fatal("Android not ready")
	}
	for _, tip := range []byte{1, 0} {
		if err := b.service.sendHID(TouchscreenReport, []byte{tip, 1, 20, 0, 40, 0}); err != nil {
			t.Fatal(err)
		}
		message, err := dbus.DecodeMessage(bus)
		if err != nil {
			t.Fatal(err)
		}
		data := message.Body[1].(map[string]dbus.Variant)["Value"].Value().([]byte)
		if !bytes.Equal(data, []byte{tip, 1, 20, 0, 40, 0, 0, 2, 0, 0, 0, 0, tip}) {
			t.Fatalf("invalid contact: %x", data)
		}
	}
}
