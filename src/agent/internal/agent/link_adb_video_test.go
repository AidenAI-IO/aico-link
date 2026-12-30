package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aico-agent/internal/agent/screenprovider"
)

func TestPhoneLinkScrcpyPackets(t *testing.T) {
	var stream bytes.Buffer
	record := func(flags uint64, size uint32, data string) {
		var h [12]byte
		binary.BigEndian.PutUint64(h[:8], flags)
		binary.BigEndian.PutUint32(h[8:], size)
		stream.Write(h[:])
		stream.WriteString(data)
	}
	record(1<<63|588, 1280, "")
	record(1<<62, 3, "cfg")
	record(1, 4, "skip")
	record(1<<61|100, 3, "idr")
	record(120, 1, "p")
	record(1<<63|1280, 588, "")
	record(124, 4, "skip")
	record(1<<62, 3, "new")
	record(1<<61|150, 3, "idr")
	got := 0
	err := readScrcpy(&stream, func(meta *screenprovider.FrameMetadata, payload []byte) error {
		got++
		want := []string{"cfgidr", "p", "newidr"}
		if got > 3 || string(payload) != want[got-1] || meta.Seq != uint64(got) || meta.Bytes != uint64(len(payload)) || meta.PixelFormat != "h264" {
			t.Fatalf("frame %d: %q %+v", got, payload, meta)
		}
		if meta.CaptureTSNS != []uint64{100000, 120000, 150000}[got-1] || (meta.Width > meta.Height) != (got == 3) {
			t.Fatalf("unexpected timestamp or orientation: %+v", meta)
		}
		return nil
	})
	if !errors.Is(err, io.EOF) || got != 3 {
		t.Fatalf("frames=%d err=%v", got, err)
	}
	for _, tt := range []struct {
		flags uint64
		size  uint32
	}{{0, 10}, {1<<63 | 1281, 640}, {1 << 62, 65537}, {1, 2<<20 + 1}, {1, 0}} {
		stream.Reset()
		if tt.flags != 0 {
			record(1<<63|588, 1280, "")
		}
		record(tt.flags, tt.size, "")
		if err := readScrcpy(&stream, nil); !errors.Is(err, screenprovider.ErrInvalidVideoFrame) {
			t.Fatalf("accepted %+v: %v", tt, err)
		}
	}
}

func TestPhoneLinkADBPreviewLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &adbVideoSession{ctx: ctx}
	l := &phoneLink{wireless: true, owner: "adb", adbVideo: session, cancel: cancel}
	s := &Server{runtime: &Runtime{link: l}}
	check := func(codec string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleADBVideo(w, httptest.NewRequest(http.MethodHead, "/api/coordinate-debug/adb-video?codec="+codec, nil))
		if w.Code != want || s.videoPreviewSessions.Load() != 0 {
			t.Fatalf("status=%d expected %d", w.Code, want)
		}
	}
	check("h265", 409)
	check("h264", 204)
	check("h264&fps=60&bitrate=3000000", 204)
	check("h264&fps=61", 400)
	w := httptest.NewRecorder()
	s.handleCoordinateDebugVideo(w, httptest.NewRequest(http.MethodHead, "/api/coordinate-debug/video?fps=60", nil))
	if w.Code != 400 {
		t.Fatal("wired video must retain the 30 fps ceiling")
	}
	if l.adbSnapshotInterval(session) != 250*time.Millisecond {
		t.Fatal("JPEG-only rate changed")
	}
	session.streaming.Store(true)
	if l.adbSnapshotInterval(session) != 1750*time.Millisecond {
		t.Fatal("did not reduce idle screenshot traffic")
	}
	l.snapshotRead = time.Now()
	if l.adbSnapshotInterval(session) != time.Second {
		t.Fatal("active Agent snapshot cadence changed")
	}
	check("h264", 409)
	session.streaming.Store(false)
	l.clear()
	check("h264", 409)
	if ctx.Err() == nil || l.adbVideo != nil {
		t.Fatal("stopped ADB session remained available")
	}
}
