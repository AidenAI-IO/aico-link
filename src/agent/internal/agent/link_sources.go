package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math/big"
	"mime/multipart"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"aico-agent/internal/agent/screenprovider"
)

// An alternate capture owns one generation. Cancel it before clearing its
// frames so a slow last read cannot overwrite the next phone's screen.
func (l *phoneLink) startSource(source, platform, host, port, id string) error {
	l.mu.Lock()
	if l.cancel != nil || l.setupCancel != nil || !l.wireless {
		l.mu.Unlock()
		return errors.New("stop current receiver first")
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.setupCancel = cancel
	l.mu.Unlock()
	var run func()
	var video *adbVideoSession
	var pin string
	var err error
	switch {
	case source == "airplay" && platform == "ios":
		run, pin, err = airPlayReceiver(ctx, l, id)
	case source == "adb" && platform == "android":
		video = &adbVideoSession{ctx: ctx}
		run, err = adbReceiver(ctx, l, host, port, video)
	default:
		err = errors.New("unsupported screen source")
	}
	l.mu.Lock()
	if ctx.Err() != nil {
		// Stop won the race. Running a cancelled receiver only executes
		// its cleanup (disconnect ADB or reap UxPlay and remove its home).
		l.mu.Unlock()
		if run != nil {
			run()
		}
		return ctx.Err()
	}
	l.setupCancel = nil
	if err != nil {
		l.mu.Unlock()
		cancel()
		return err
	}
	l.clear()
	l.adbVideo = video
	l.cancel = cancel
	l.owner, l.pin = source, pin
	l.mu.Unlock()
	go func() {
		defer cancel()
		run()
		l.mu.Lock()
		defer l.mu.Unlock()
		if ctx.Err() == nil {
			l.clear()
		}
	}()
	return nil
}

func (l *phoneLink) publish(ctx context.Context, source string, frame []byte) bool {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || !bytes.HasSuffix(frame, []byte{0xff, 0xd9}) {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil || !l.wireless || l.owner != source {
		return false
	}
	l.store(source, frame, cfg.Width, cfg.Height)
	return true
}

func (l *phoneLink) store(source string, frame []byte, width, height int) {
	l.received, l.frame, l.source = time.Now(), frame, source
	l.meta = frameMetadata{Seq: l.meta.Seq + 1, Bytes: uint64(len(frame)), Width: uint32(width), Height: uint32(height), SourceWidth: uint32(width), SourceHeight: uint32(height), PixelFormat: "jpeg"}
	l.signal()
}

// While H.264 is active, only the geometry checks need the full-size
// snapshot unless the Agent or another JPEG viewer is reading it. Leave
// headroom for the transfer under the three-second freshness limit.
func (l *phoneLink) adbSnapshotInterval(video *adbVideoSession) time.Duration {
	if !video.streaming.Load() {
		return 250 * time.Millisecond
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.snapshotRead) < 3*time.Second {
		return time.Second
	}
	return 1750 * time.Millisecond
}

func adbReceiver(ctx context.Context, l *phoneLink, host, port string, video *adbVideoSession) (func(), error) {
	// Use only the authenticated requesting handset's address, never an
	// arbitrary device from "adb devices" or the USB fallback.
	if validateAndroidADBPairHost(host) != nil || (port != "" && validatePort("connect port", port) != nil) {
		return nil, errors.New("check wireless debugging port")
	}
	connect, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	if port == "" {
		var err error
		port, err = discoverADBPort(connect, net.ParseIP(host))
		if err != nil {
			return nil, err
		}
	}
	target := net.JoinHostPort(host, port)
	if _, err := defaultAndroidADBRunner(connect, "connect", target); err != nil {
		return nil, errors.New("wireless ADB connect failed")
	}
	disconnect := func() {
		cleanup, done := context.WithTimeout(context.Background(), 2*time.Second)
		defer done()
		_, _ = defaultAndroidADBRunner(cleanup, "disconnect", target)
	}
	if state, err := defaultAndroidADBRunner(connect, "-s", target, "get-state"); err != nil || strings.TrimSpace(state) != "device" {
		disconnect()
		return nil, errors.New("pair wireless ADB first")
	}
	video.target = target
	adb := screenprovider.NewWirelessADB(target)
	return func() {
		defer disconnect()
		failures := 0
		for ctx.Err() == nil {
			start := time.Now()
			_, frame, err := adb.WirelessJPEG(ctx)
			// Rate-limit frame starts, not the time after each transfer.
			// Keep single-frame failures from ending a paired session.
			delay := l.adbSnapshotInterval(video) - time.Since(start)
			if err != nil || !l.publish(ctx, "adb", frame) {
				failures++
				if failures >= 3 {
					return
				}
				delay = time.Duration(failures) * 250 * time.Millisecond
			} else {
				failures = 0
			}
			if delay > 0 && sleepWithContext(ctx, delay) != nil {
				return
			}
		}
	}, nil
}

// Use the Debian UxPlay GStreamer sink, not a shell pipeline or a public
// RTP port. Only the receiver process sees the private configuration.
func airPlayReceiver(ctx context.Context, l *phoneLink, id string) (func(), string, error) {
	binary, err := exec.LookPath("uxplay")
	if err != nil {
		return nil, "", errors.New("AirPlay receiver not installed")
	}
	n, err := rand.Int(rand.Reader, big.NewInt(9000))
	if err != nil {
		return nil, "", err
	}
	pin := fmt.Sprint(n.Int64() + 1000)
	dir, err := os.MkdirTemp("", "aico-air-")
	if err != nil {
		return nil, "", err
	}
	started := false
	defer func() {
		if !started {
			os.RemoveAll(dir)
		}
	}()
	config := filepath.Join(dir, ".uxplayrc")
	if err = os.WriteFile(config, []byte("pin "+pin+"\n"), 0600); err != nil {
		return nil, "", err
	}
	for _, path := range []string{config, dir} {
		if err = os.Chown(path, 65534, 65534); err != nil {
			return nil, "", err
		}
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	defer write.Close()
	cmd := exec.CommandContext(ctx, "/usr/bin/setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "--no-new-privs", binary,
		"-n", "Aico Air-"+id, "-nh", "-m", "-as", "0", "-s", "640x360", "-fps", "15", "-vd", "avdec_h264",
		"-vs", "jpegenc quality=75 ! multipartmux boundary=aicoframe ! fdsink fd=3")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "UXPLAYRC=" + config}
	cmd.ExtraFiles = []*os.File{write}
	if err := cmd.Start(); err != nil {
		read.Close()
		return nil, "", err
	}
	started = true
	return func() {
		defer os.RemoveAll(dir)
		defer read.Close()
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		frames := multipart.NewReader(read, "aicoframe")
		for ctx.Err() == nil {
			part, err := frames.NextPart()
			if err != nil {
				return
			}
			data, err := io.ReadAll(io.LimitReader(part, (1<<20)+1))
			if err != nil || len(data) > 1<<20 || !l.publish(ctx, "airplay", data) {
				return
			}
		}
	}, pin, nil
}
