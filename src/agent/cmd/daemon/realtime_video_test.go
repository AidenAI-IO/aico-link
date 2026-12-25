package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent"
	"aico-agent/internal/agent/screenprovider"
	"aico-agent/internal/configupdate"
)

func TestRealtimeScreenVideoOptIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.toml")
	const source = `[voice_settings.mode]
input_mode = "realtime"
[voice_settings.realtime]
provider = "gateway"
[voice_settings.realtime.providers.gateway]
type = "openai"
api_key = "test"
model = "gpt-live-1.2"
`
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	load := func() agent.Config {
		t.Helper()
		cfg, err := agent.LoadRuntimeConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	check := func(cfg agent.Config, textOnly, want bool) {
		t.Helper()
		session, _ := realtimeSessionSetup(cfg, nil, nil, textOnly)
		if strings.Contains(session.Instructions, "Screen sharing:") != want || strings.Contains(session.Instructions, "no live view") == want {
			t.Fatal("screen instructions disagree with the session's video capability")
		}
		if session.ScreenVideo != want {
			t.Fatalf("%s/%s text=%t: screen video = %t, want %t", cfg.VoiceModel.Provider, cfg.VoiceModel.Model, textOnly, session.ScreenVideo, want)
		}
	}
	check(load(), false, false)
	if _, err := configupdate.NewService().Update(path, []byte(`{"config":{"voice_model_providers":{"gateway":{"screen_video":true}}}}`)); err != nil {
		t.Fatal(err)
	}
	cfg := load()
	check(cfg, false, true)
	check(cfg, true, false)
	cfg.EnvironmentBridge.Enabled = true
	check(cfg, false, false)
	cfg.EnvironmentBridge.Enabled = false
	cfg.VoiceModel.Model = "gpt-live-1.1"
	check(cfg, false, false)
	cfg.VoiceModel.Model = "gpt-live-1.2"
	cfg.VoiceModel.Provider = "moss"
	check(cfg, false, false)
	if _, err := configupdate.NewService().Update(path, []byte(`{"config":{"voice_model_providers":{"gateway":{"screen_video":false}}}}`)); err != nil {
		t.Fatal(err)
	}
	check(load(), false, false)
}

type screenVideoSink chan []byte

func (s screenVideoSink) SendVideo(_ context.Context, data []byte, _ time.Duration) error {
	s <- data
	return nil
}

func TestRealtimeScreenVideoSubscription(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "frames.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline := time.Now().Add(4 * time.Second)
	_ = listener.SetDeadline(deadline)
	sink := make(screenVideoSink, 1)
	stop := startRealtimeScreenVideo(t.Context(), socket, sink, nil, nil)
	defer stop()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	header, _, err := screenprovider.ReadUDSMessage(conn)
	if err != nil {
		t.Fatal(err)
	}
	var request struct{ Method, Format string }
	if json.Unmarshal(header, &request) != nil || request.Method != "video_stream" || request.Format != "h264" {
		t.Fatalf("unexpected frame subscription: %s", header)
	}
	unit := []byte{0, 0, 0, 1, 0x65, 0x88}
	reply := `{"method":"video_stream","status":"OK","frame":{"seq":"42","capture_ts_ns":"1000000000","width":1920,"height":1080,"pixel_format":"h264","bytes":"6"}}`
	if err := screenprovider.WriteUDSMessage(conn, []byte(reply), unit); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink:
		if !bytes.Equal(got, unit) {
			t.Fatal("H264 access unit changed")
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("missing screen frame")
	}
	stop()
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("subscription still open: %v", err)
	}
}
