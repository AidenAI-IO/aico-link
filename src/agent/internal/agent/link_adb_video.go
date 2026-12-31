package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"time"

	"aico-agent/internal/agent/screenprovider"
)

// The packet layout and server arguments are version-specific. Keep the
// digest in sync with the Debian staging script. No audio or input channel.
const adbMaxFPS = 60
const scrcpyServer = "/usr/lib/aico/scrcpy-server-v5.2"
const scrcpySHA256 = "24c077cb675b72adfa759e9d46a561585201a999fba172e196de85c71aae7e56"

type adbVideoSession struct {
	ctx       context.Context
	target    string
	streaming atomic.Bool
}

func (l *phoneLink) adbPreview() *adbVideoSession {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.wireless || l.owner != "adb" || l.adbVideo == nil || l.adbVideo.ctx.Err() != nil {
		return nil
	}
	return l.adbVideo
}

func verifyScrcpy() error {
	file, err := os.Open(scrcpyServer)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	if _, err = io.Copy(h, file); err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != scrcpySHA256 {
		return errors.New("unexpected scrcpy server version")
	}
	return nil
}

// Use the verified wireless ADB serial, even when multiple phones are paired.
// Each viewer owns a distinct Android socket and an ephemeral loopback forward.
func (a *adbVideoSession) stream(ctx context.Context, fps, bitrate int, consume func(*screenprovider.FrameMetadata, []byte) error) error {
	if !a.streaming.CompareAndSwap(false, true) {
		return errors.New("ADB encoder already in use")
	}
	defer a.streaming.Store(false)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(a.ctx, cancel)
	defer stop()
	if err := verifyScrcpy(); err != nil {
		return err
	}
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	nonce[0] &= 0x7f
	id := fmt.Sprintf("%x", nonce)
	jar := "/data/local/tmp/aico-scrcpy-" + id + ".jar"
	run := func(parent context.Context, args ...string) (string, error) {
		timeout, done := context.WithTimeout(parent, 6*time.Second)
		defer done()
		return defaultAndroidADBRunner(timeout, append([]string{"-s", a.target}, args...)...)
	}
	if _, err := run(ctx, "push", scrcpyServer, jar); err != nil {
		return errors.New("cannot stage Android encoder")
	}
	defer func() { _, _ = run(context.Background(), "shell", "rm", "-f", jar) }()
	port, err := run(ctx, "forward", "tcp:0", "localabstract:scrcpy_"+id)
	if err != nil || validatePort("forward", port) != nil {
		return errors.New("ADB video forward unavailable")
	}
	defer func() { _, _ = run(context.Background(), "forward", "--remove", "tcp:"+port) }()

	cmd := exec.CommandContext(ctx, "adb", "-s", a.target, "shell", "CLASSPATH="+jar, "app_process", "/", "com.genymobile.scrcpy.Server", "5.2",
		"scid="+id, "tunnel_forward=true", "audio=false", "control=false", "power_on=false", "clipboard_autosync=false",
		"send_device_meta=false", "send_dummy_byte=true", "send_stream_meta=true", "send_frame_meta=true",
		"video_codec=h264", "video_codec_options=i-frame-interval=1", "max_size=1280",
		"max_fps="+strconv.Itoa(min(fps, adbMaxFPS)), "video_bit_rate="+strconv.Itoa(min(bitrate, 4000000)))
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	conn, err := openScrcpy(ctx, "127.0.0.1:"+port)
	if err != nil {
		return err
	}
	defer conn.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer closeOnCancel()
	reader := bufio.NewReaderSize(conn, 32*1024)
	var codec [4]byte
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err = io.ReadFull(reader, codec[:]); err != nil || string(codec[:]) != "h264" {
		return errors.New("invalid scrcpy video header")
	}
	started := false
	return readScrcpy(reader, func(meta *screenprovider.FrameMetadata, data []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !started {
			// The first frame must arrive promptly. Static screens may then
			// remain silent indefinitely. Cancellation closes the socket.
			if err := conn.SetReadDeadline(time.Time{}); err != nil {
				return err
			}
			started = true
		}
		return consume(meta, data)
	})
}

// The forward exists before app_process listens. The dummy byte confirms
// that the remote socket was actually accepted.
func openScrcpy(ctx context.Context, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", address)
		if err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			var dummy [1]byte
			if _, err = io.ReadFull(conn, dummy[:]); err == nil && dummy[0] == 0 {
				return conn, nil
			}
			_ = conn.Close()
		}
		if sleepWithContext(ctx, 100*time.Millisecond) != nil {
			break
		}
	}
	return nil, errors.New("Android video encoder did not start")
}

// scrcpy 5.2 sends a 12-byte big-endian session record on each resize,
// followed by codec configuration and timestamped Annex B access units.
func readScrcpy(r io.Reader, consume func(*screenprovider.FrameMetadata, []byte) error) error {
	const session, config, key uint64 = 1 << 63, 1 << 62, 1 << 61
	var width, height uint32
	var params []byte
	var seq, previous uint64
	needKey := true
	var header [12]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return err
		}
		flags := binary.BigEndian.Uint64(header[:8])
		size := binary.BigEndian.Uint32(header[8:])
		if flags&session != 0 {
			width, height = binary.BigEndian.Uint32(header[4:8]), size
			if width < 1 || height < 1 || width > 1280 || height > 1280 {
				return screenprovider.ErrInvalidVideoFrame
			}
			params = nil
			needKey = true
			continue
		}
		if width == 0 || size == 0 || size > 2<<20 || (flags&config != 0 && size > 64<<10) {
			return screenprovider.ErrInvalidVideoFrame
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return err
		}
		if flags&config != 0 {
			params = payload
			continue
		}
		if flags&key != 0 {
			if len(params) > 0 {
				payload = append(params[:len(params):len(params)], payload...)
			}
			needKey = false
		}
		if needKey {
			continue
		}
		pts := flags & (key - 1)
		if pts > ^uint64(0)/1000 {
			return screenprovider.ErrInvalidVideoFrame
		}
		ts := max(previous+1, pts*1000)
		previous = ts
		seq++
		meta := &screenprovider.FrameMetadata{Seq: seq, Width: width, Height: height, SourceWidth: width, SourceHeight: height,
			CaptureTSNS: ts, Bytes: uint64(len(payload)), PixelFormat: "h264"}
		if err := consume(meta, payload); err != nil {
			return err
		}
	}
}
