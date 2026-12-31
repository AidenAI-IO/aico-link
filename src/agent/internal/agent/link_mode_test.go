package agent

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/ble"
	"aico-agent/internal/lanaccess"
	"aico-agent/internal/localtls"
	"golang.org/x/net/dns/dnsmessage"
)

func TestPhoneLinkExclusiveScreen(t *testing.T) {
	for platform, source := range map[string]string{"ios": "replaykit", "android": "projection"} {
		t.Run(platform, func(t *testing.T) {
			dir := t.TempDir()
			l := newPhoneLink(dir)
			if l.active() {
				t.Fatal("fresh board must use cable")
			}
			if err := l.set("wireless"); err != nil {
				t.Fatal(err)
			}
			l = newPhoneLink(dir)
			if !l.active() {
				t.Fatal("lost mode after restart")
			}
			p := screenprovider.NewFallbackFromSources(nil, nil)
			l.attach(&ToolSet{screenProvider: p})
			l.ticket = "current"
			l.owner = platform
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 30, 50)), nil); err != nil {
				t.Fatal(err)
			}
			post := func(ticket, stamp string, data []byte, want int) {
				req := httptest.NewRequest("POST", "/api/link/frame", bytes.NewReader(data))
				req.Header.Set("Content-Type", "image/jpeg")
				req.Header.Set("X-Capture-Source", source)
				req.Header.Set("X-Capture-Ticket", ticket)
				req.Header.Set("X-Capture-Uptime-Ns", stamp)
				w := httptest.NewRecorder()
				l.receive(w, req)
				if w.Code != want {
					t.Fatalf("upload %d: %s", w.Code, w.Body)
				}
			}
			post("old", "1", buf.Bytes(), 409)
			post("current", "1", []byte("bad"), 400)
			post("current", "3", buf.Bytes(), 204)
			post("current", "2", buf.Bytes(), 204)
			meta, b, info, err := p.LatestFrameWithFormat("jpeg", 0, false, screenprovider.CropHint{})
			if err != nil || !bytes.Equal(b, buf.Bytes()) || info.Backend != source || meta.Seq != 1 {
				t.Fatalf("%v %+v %+v", err, info, meta)
			}
			if _, err := newFrameCapturer(p)(t.Context()); err != nil {
				t.Fatal(err)
			}
			l.received = time.Now().Add(-4 * time.Second)
			if _, _, _, err = p.LatestFrame(); err == nil || err.Error() != "no fresh screen share, start sharing in Aico App" {
				t.Fatalf("expired stream: %v", err)
			}
			if err = l.set("wired"); err != nil {
				t.Fatal(err)
			}
			post("current", "4", buf.Bytes(), 409)
			if l.ticket != "" || len(l.frame) != 0 || p.Exclusive() != nil {
				t.Fatal("old session survived")
			}
		})
	}
}
func TestLinkDiscoveryRecords(t *testing.T) {
	msg := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Answers: linkRecords("abcd", net.IPv4(192, 168, 1, 4), 8443, 60)}
	b, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	var parsed dnsmessage.Message
	if err := parsed.Unpack(b); err != nil {
		t.Fatal(err)
	}
	answers := parsed.Answers
	if answers[0].Body.(*dnsmessage.PTRResource).PTR != answers[1].Header.Name || answers[1].Body.(*dnsmessage.SRVResource).Target != answers[3].Header.Name {
		t.Fatal("unresolvable service")
	}
}

func TestPhoneLinkAdmissionAndMode(t *testing.T) {
	dir := t.TempDir()
	access := lanaccess.NewState(dir+"/enabled", dir+"/password", dir+"/secret")
	authority, err := localtls.Load(dir + "/tls")
	if err != nil {
		t.Fatal(err)
	}
	l := newPhoneLink(dir)
	var wifi net.IP
	var status ble.RuntimeStatus
	s := &Server{runtime: &Runtime{link: l, config: DefaultConfig()}, lanAccess: access, httpsAuthority: authority,
		bleStatusRequest: func(context.Context, string) (ble.RuntimeStatus, error) { return status, nil }}
	handler := lanaccess.Guard(access, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handleLinkAt(w, r, wifi) }))
	change := func(usb bool, address, token, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("PUT", address+"/api/link/mode", strings.NewReader(body))
		r.RemoteAddr = "192.168.1.10:3522"
		ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.2"), Port: 8443})
		r = r.WithContext(lanaccess.WithUSB(ctx, usb))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: want %d, got %d %s", address, body, want, w.Code, w.Body)
		}
	}
	const usb = "http://192.168.42.1:8080"
	const lan = "https://192.168.1.2:8443"
	const mode = `{"mode":"wireless"}`
	const share = `{"mode":"wireless","platform":"ios","share":true}`
	change(true, usb, "", mode, 409)
	status = ble.RuntimeStatus{BondedDeviceCount: 1, TrustedDeviceAddr: "trusted"}
	change(true, usb, "", mode, 200)
	change(true, usb, "", share, 409)
	change(true, usb, "", `{"mode":"wired"}`, 200)
	status = ble.RuntimeStatus{}
	wifi = net.ParseIP("192.168.1.2")
	release, _, _ := s.runtime.devicePermission.tryAcquire("worker")
	change(true, usb, "", mode, 409)
	release()
	change(true, usb, "", mode, 200)
	change(false, lan, "", share, 403)
	if err := access.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	change(false, lan, "", share, 403)
	if err := access.SetPassword("test-board"); err != nil {
		t.Fatal(err)
	}
	token, _, err := access.IssueToken(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	change(false, lan, "", share, 401)
	change(false, "http://192.168.1.2:8080", token, share, 403)
	change(false, lan, token, `{"mode":"wireless","platform":"android","share":true}`, 409)
	change(false, lan, token, share, 200)
	if l.ticket == "" {
		t.Fatal("missing ticket")
	}
	setup, cancel := context.WithCancel(t.Context())
	defer cancel()
	l.setupCancel = cancel
	release, _, _ = s.runtime.devicePermission.tryAcquire("worker")
	const stop = `{"mode":"wireless","platform":"android","source":"stop"}`
	change(true, usb, "", stop, 401)
	change(true, usb, token, stop, 200)
	release()
	if setup.Err() == nil || l.ticket != "" {
		t.Fatal("USB stop did not cancel pending setup")
	}
	change(false, lan, token, share, 200)
	change(false, lan, token, `{"mode":"wireless","platform":"ios","source":"stop"}`, 200)
	if l.ticket != "" {
		t.Fatal("stale ticket after stop")
	}
}

func TestPhoneLinkCancelReceiver(t *testing.T) {
	l := newPhoneLink(t.TempDir())
	if err := l.set("wireless"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l.cancel = cancel
	l.owner = "airplay"
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 16, 32)), nil); err != nil {
		t.Fatal(err)
	}
	if !l.publish(ctx, "airplay", frame.Bytes()) {
		t.Fatal("receiver rejected")
	}
	if err := l.set("wired"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil || l.publish(ctx, "airplay", frame.Bytes()) || l.frame != nil {
		t.Fatal("stale receiver survived mode switch")
	}
}

func TestPhoneLinkExpiredTicketAndBoardInput(t *testing.T) {
	t.Setenv("AICO_BLE_SERVICE_SOCKET", "/run/ble_service/ble_service.sock")
	if (HIDConfig{InputBackend: "adb"}).InputBackendADB() {
		t.Fatal("board enabled ADB input")
	}
	l := &phoneLink{wireless: true, ticket: "issued", owner: "ios", ticketIssued: time.Now().Add(-3 * time.Minute), received: time.Now()}
	l.expire(true)
	if l.ticket == "" {
		t.Fatal("active upload expired")
	}
	l.received = time.Now().Add(-3 * time.Minute)
	l.expire(true)
	if l.ticket != "" || !l.active() {
		t.Fatal("abandoned session retained or mode lost")
	}
	l.owner = "adb"
	l.expire(false)
	if l.owner != "" {
		t.Fatal("receiver survived LAN revocation")
	}
}

func TestPhoneLinkADBConnectPortOnlyAcceptsLivePhoneService(t *testing.T) {
	phone := net.IPv4(192, 168, 1, 10)
	for _, tt := range []struct {
		name, service string
		peer          net.IP
		ttl           uint32
		want          string
	}{
		{"current phone", adbConnectService, phone, 120, "33407"},
		{"other phone", adbConnectService, net.IPv4(192, 168, 1, 11), 120, ""},
		{"pairing dialog", "_adb-tls-pairing._tcp.local.", phone, 120, ""},
		{"withdrawn", adbConnectService, phone, 0, ""},
		{"wrong service", "other" + adbConnectService, phone, 120, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := dnsmessage.Message{Header: dnsmessage.Header{Response: true}, Additionals: []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("adb-phone." + tt.service), Class: dnsmessage.ClassINET | 0x8000, TTL: tt.ttl},
				Body:   &dnsmessage.SRVResource{Port: 33407, Target: dnsmessage.MustNewName("phone.local.")},
			}}}
			packet, err := msg.Pack()
			if err != nil {
				t.Fatal(err)
			}
			if got := adbConnectPort(packet, &net.UDPAddr{IP: tt.peer, Port: 5353}, phone); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
