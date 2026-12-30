package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/lanaccess"
)

// The persisted preference is independent of the short-lived broadcast.
// Never fall through to a different display after a wireless disconnect.
type phoneLink struct {
	mu           sync.Mutex
	path         string
	wireless     bool
	ticket       string
	ticketIssued time.Time
	cancel       context.CancelFunc
	setupCancel  context.CancelFunc
	adbVideo     *adbVideoSession
	pin          string
	owner        string
	source       string
	stamp        uint64
	received     time.Time
	snapshotRead time.Time
	frame        []byte
	meta         frameMetadata
	changed      chan struct{}
}

func newPhoneLink(dir string) *phoneLink {
	l := &phoneLink{}
	if dir != "" {
		l.path = filepath.Join(dir, "connection-mode")
		data, _ := os.ReadFile(l.path)
		l.wireless = string(data) == "wireless\n"
	}
	return l
}

func (l *phoneLink) active() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wireless
}

func (l *phoneLink) signal() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

func (l *phoneLink) clear() {
	if l.setupCancel != nil {
		l.setupCancel()
		l.setupCancel = nil
	}
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	l.adbVideo = nil
	l.pin = ""
	l.frame = nil
	l.source = ""
	l.received = time.Time{}
	l.snapshotRead = time.Time{}
	l.stamp = 0
	l.ticket = ""
	l.ticketIssued = time.Time{}
	l.owner = ""
	l.signal()
}

func (l *phoneLink) set(mode string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if mode != "wired" && mode != "wireless" {
		return errors.New("invalid mode")
	}
	if l.wireless == (mode == "wireless") {
		return nil
	}
	if err := writeFileAtomic(l.path, []byte(mode+"\n"), 0600); err != nil {
		return err
	}
	l.clear()
	l.wireless = mode == "wireless"
	return nil
}

// Drop abandoned uploads and stop external processes when the LAN is revoked.
func (l *phoneLink) expire(available bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.owner == "" && l.setupCancel == nil {
		return
	}
	if !available || (l.ticket != "" && time.Since(l.ticketIssued) > 2*time.Minute && time.Since(l.received) > 2*time.Minute) {
		l.clear()
	}
}

func (l *phoneLink) fresh() bool {
	return l.wireless && len(l.frame) > 0 && time.Since(l.received) < 3*time.Second
}

func (l *phoneLink) LatestFrameWithFormat(format string, _ int, _ bool, _ screenprovider.CropHint) (*frameMetadata, []byte, screenCaptureInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.fresh() {
		return nil, nil, screenCaptureInfo{}, errors.New("no fresh screen share, start sharing in Aico App")
	}
	// Raw observation callers (stability and tap guards) also accept JPEG.
	if format != "jpeg" && format != "raw" {
		return nil, nil, screenCaptureInfo{}, errors.New("unsupported wireless image format")
	}
	meta := l.meta
	return &meta, l.frame, screenCaptureInfo{Backend: l.source}, nil
}

type wirelessSource struct{ *phoneLink }

func (s wirelessSource) LatestFrameWithFormat(f string, q int, c bool, h screenprovider.CropHint) (*frameMetadata, []byte, error) {
	return s.frameFor(f, q, c, h)
}
func (s wirelessSource) LastCaptureInfo() screenCaptureInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return screenCaptureInfo{Backend: s.source}
}
func (l *phoneLink) attach(tools *ToolSet) {
	if tools == nil || l == nil {
		return
	}
	if p, ok := tools.ScreenProvider().(*screenprovider.Fallback); ok {
		p.Exclusive = func() screenprovider.Source {
			if l.active() {
				return wirelessSource{l}
			}
			return nil
		}
	}
}

func (l *phoneLink) LatestFrame() (*frameMetadata, []byte, error) {
	return l.frameFor("jpeg", 0, false, screenprovider.CropHint{})
}
func (l *phoneLink) frameFor(format string, q int, crop bool, h screenprovider.CropHint) (*frameMetadata, []byte, error) {
	l.mu.Lock()
	l.snapshotRead = time.Now()
	l.mu.Unlock()
	m, b, _, err := l.LatestFrameWithFormat(format, q, crop, h)
	return m, b, err
}

func (l *phoneLink) next(ctx context.Context, after uint64) (uint64, string, []byte, error) {
	for {
		l.mu.Lock()
		if !l.fresh() {
			l.mu.Unlock()
			return 0, "", nil, errors.New("screen share expired")
		}
		l.snapshotRead = time.Now()
		if l.meta.Seq != after {
			seq, source, data := l.meta.Seq, l.source, l.frame
			l.mu.Unlock()
			return seq, source, data, nil
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return 0, "", nil, ctx.Err()
		case <-ch:
		case <-time.After(time.Second):
		}
	}
}

func (s *Server) link() *phoneLink {
	if s.runtime == nil {
		return nil
	}
	return s.runtime.link
}

func wifiIP() net.IP {
	iface, err := net.InterfaceByName("wlan0")
	if err != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagRunning == 0 {
		return nil
	}
	addrs, _ := iface.Addrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.To4()
		}
	}
	return nil
}

func (s *Server) authenticatedWifi(r *http.Request, ip net.IP) bool {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return r.TLS != nil && local != nil && ip != nil && ip.Equal(local.IP) && s.lanAccess != nil && s.lanAccess.Enabled() && s.lanAccess.PasswordSet() && lanaccess.IsAdmitted(r)
}

func (s *Server) handlePhoneLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.handleLinkAt(w, r, wifiIP())
}

func (s *Server) handleLinkAt(w http.ResponseWriter, r *http.Request, ip net.IP) {
	l := s.link()
	if l == nil || s.lanAccess == nil || s.httpsAuthority == nil {
		http.NotFound(w, r)
		return
	}
	usb := lanaccess.IsUSB(r)
	lan := s.authenticatedWifi(r, ip)
	if !usb && !lan {
		http.Error(w, "use USB or authenticated Wi-Fi HTTPS", 403)
		return
	}
	if r.URL.Path == "/api/link/frame" {
		if !lan || r.Method != "POST" {
			http.Error(w, "Wi-Fi upload required", 403)
			return
		}
		l.receive(w, r)
		return
	}
	if r.URL.Path != "/api/link/mode" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	status, err := s.bluetoothStatusRequest()(ctx, s.bluetoothServiceSocketPath())
	bonded := err == nil && status.BondedDeviceCount == 1 && status.TrustedDeviceAddr != ""
	cfg := s.runtime.ConfigSnapshot()
	platform := cfg.DevicePlatformOrDefault()
	var ticket string
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	id := s.httpsAuthority.DiscoveryID()

	switch r.Method {
	case "GET":
	case "PUT":
		var req struct {
			Mode     string `json:"mode"`
			Source   string `json:"source"`
			Port     string `json:"port"`
			Share    bool   `json:"share"`
			Platform string `json:"platform"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req) != nil || (req.Mode != "wired" && req.Mode != "wireless") {
			http.Error(w, "invalid mode", 400)
			return
		}
		if req.Mode == "wired" && (req.Share || req.Source != "") {
			http.Error(w, "wired mode has no wireless source", 400)
			return
		}
		// Stopping capture must always be available, including during an Agent task.
		if req.Source == "stop" && !req.Share {
			l.mu.Lock()
			l.clear()
			l.mu.Unlock()
			break
		}
		if req.Mode == "wireless" {
			if !bonded && ip == nil {
				http.Error(w, "pair Bluetooth or connect Wi-Fi first", 409)
				return
			}
			if (req.Share || req.Source != "") && (!lan || req.Platform != platform || (req.Share && req.Source != "")) {
				http.Error(w, "complete setup on Wi-Fi with the configured phone type", 409)
				return
			}
			if cfg.EnvironmentBridge.Enabled {
				http.Error(w, "external environment active", 409)
				return
			}
		}
		release, _, _ := s.runtime.devicePermission.tryAcquire("")
		if release == nil {
			http.Error(w, "device busy", 409)
			return
		}
		defer release()
		if req.Source != "" {
			if !l.active() {
				http.Error(w, "select wireless first", 409)
				return
			}
			if err := l.startSource(req.Source, platform, host, req.Port, id[:6]); err != nil {
				if errors.Is(err, errADBDiscovery) {
					http.Error(w, "adb discovery unavailable", 409)
					return
				}
				http.Error(w, "source unavailable", 409)
				return
			}
		}
		if err := l.set(req.Mode); err != nil {
			http.Error(w, "cannot save mode", 500)
			return
		}
		if req.Share && req.Mode == "wireless" {
			l.mu.Lock()
			l.clear()
			ticket = rand.Text()
			l.ticket = ticket
			l.ticketIssued = time.Now()
			l.owner = platform
			l.mu.Unlock()
		}
	default:
		http.Error(w, "method not allowed", 405)
		return
	}
	mode := "wired"
	l.mu.Lock()
	if l.wireless {
		mode = "wireless"
	}
	fresh, source := l.fresh(), l.source
	owner, pin := l.owner, l.pin
	l.mu.Unlock()
	out := map[string]any{
		"mode": mode, "platform": platform, "id": id,
		"bluetooth_paired": bonded, "hid_ready": status.HIDReady,
		"wifi_connected": ip != nil, "lan_enabled": s.lanAccess.Enabled(),
		"password_set": s.lanAccess.PasswordSet(), "sharing": fresh,
		"source": source, "receiver": owner,
	}
	if lan {
		out["client_ip"] = host
		if pin != "" {
			out["airplay_name"] = "Aico Air-" + id[:6]
			out["airplay_pin"] = pin
		}
	}
	if ticket != "" {
		out["ticket"] = ticket
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (l *phoneLink) receive(w http.ResponseWriter, r *http.Request) {
	source := r.Header.Get("X-Capture-Source")
	ticket := r.Header.Get("X-Capture-Ticket")
	stamp, err := strconv.ParseUint(r.Header.Get("X-Capture-Uptime-Ns"), 10, 64)
	l.mu.Lock()
	allowed := l.wireless && ticket != "" && ticket == l.ticket && ((l.owner == "ios" && (source == "sck" || source == "replaykit")) || (l.owner == "android" && source == "projection"))
	l.mu.Unlock()
	if !allowed {
		http.Error(w, "inactive broadcast", 409)
		return
	}
	if err != nil || stamp == 0 || r.Header.Get("Content-Type") != "image/jpeg" {
		http.Error(w, "invalid frame", 400)
		return
	}
	frame, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "invalid frame size", 413)
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame))
	if err != nil || !bytes.HasSuffix(frame, []byte{0xff, 0xd9}) || cfg.Width < 1 || cfg.Height < 1 || max(cfg.Width, cfg.Height) > 1280 {
		http.Error(w, "invalid JPEG", 400)
		return
	}
	l.mu.Lock()
	if ticket != l.ticket {
		l.mu.Unlock()
		http.Error(w, "broadcast ended", 409)
		return
	}
	if stamp > l.stamp {
		l.stamp = stamp
		l.store(source, frame, cfg.Width, cfg.Height)
	}
	l.mu.Unlock()
	w.WriteHeader(204)
}
