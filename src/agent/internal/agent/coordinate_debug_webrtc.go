package agent

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"nhooyr.io/websocket"

	"aico-agent/internal/agent/screenprovider"
)

func previewCodec(codec string) webrtc.RTPCodecCapability {
	capability := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e028"}
	if codec == "h265" {
		capability.MimeType = webrtc.MimeTypeH265
		capability.SDPFmtpLine = "profile-id=1;tier-flag=0;level-id=120;tx-mode=SRST"
	}
	capability.RTCPFeedback = []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}}
	return capability
}

// Each attempt negotiates exactly one codec. The browser tries HEVC Main first,
// then creates a fresh H.264 session if HEVC cannot be negotiated or decoded.
func newPreviewPeer(codec string) (*webrtc.PeerConnection, error) {
	engine := &webrtc.MediaEngine{}
	err := engine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: previewCodec(codec), PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo)
	if err != nil {
		return nil, err
	}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	return webrtc.NewAPI(webrtc.WithMediaEngine(engine), webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
}

func (s *Server) handleADBVideo(w http.ResponseWriter, r *http.Request) {
	video := s.link().adbPreview()
	if video == nil || r.URL.Query().Get("codec") != "h264" || video.streaming.Load() {
		http.Error(w, "ADB video unavailable", http.StatusConflict)
		return
	}
	s.servePreviewVideo(w, r, video)
}

func (s *Server) handleCoordinateDebugVideo(w http.ResponseWriter, r *http.Request) {
	s.servePreviewVideo(w, r, nil)
}

func (s *Server) servePreviewVideo(w http.ResponseWriter, r *http.Request, wireless *adbVideoSession) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "Invalid video options", http.StatusBadRequest)
		return
	}
	maxFPS := 30
	if wireless != nil {
		maxFPS = adbMaxFPS
	}
	fps, bitrate := maxFPS, 4000000
	for _, option := range []struct {
		name     string
		min, max int
		out      *int
	}{{"fps", 1, maxFPS, &fps}, {"bitrate", 128000, 20000000, &bitrate}} {
		if values, ok := query[option.name]; ok {
			value, err := strconv.Atoi(values[0])
			if len(values) != 1 || err != nil || value < option.min || value > option.max {
				http.Error(w, "Invalid "+option.name, 400)
				return
			}
			*option.out = value
		}
	}
	control := query.Get("control") == "1"
	if values, ok := query["control"]; ok && (len(values) != 1 || (values[0] != "0" && values[0] != "1")) {
		http.Error(w, "Invalid control", 400)
		return
	}
	codec := "h264" // Preserve existing signaling clients that omit the option.
	if values, ok := query["codec"]; ok {
		if len(values) != 1 || (values[0] != "h264" && values[0] != "h265") {
			http.Error(w, "Invalid codec", 400)
			return
		}
		codec = values[0]
	}
	if s.runtime == nil {
		http.Error(w, "Frame Service is not configured", 503)
		return
	}
	// The browser cannot inspect a rejected WebSocket upgrade's HTTP status.
	// Use the same route for an authorization-aware probe before each attempt.
	if r.Method == http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.videoPreviewSessions.Add(1) > 2 {
		s.videoPreviewSessions.Add(-1)
		http.Error(w, "Too many video previews", 429)
		return
	}
	defer s.videoPreviewSessions.Add(-1)
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(256 * 1024)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	write := func(value any) error {
		body, err := json.Marshal(value)
		if err != nil {
			return err
		}
		sendCtx, done := context.WithTimeout(ctx, 3*time.Second)
		defer done()
		return conn.Write(sendCtx, websocket.MessageText, body)
	}
	fail := func(err error, retryable, codecUnavailable bool) {
		_ = write(map[string]any{"type": "error", "error": err.Error(), "retryable": retryable, "codec_unavailable": codecUnavailable})
	}
	readCtx, done := context.WithTimeout(ctx, 10*time.Second)
	kind, body, err := conn.Read(readCtx)
	done()
	var offer webrtc.SessionDescription
	if err != nil || kind != websocket.MessageText || json.Unmarshal(body, &offer) != nil || offer.Type != webrtc.SDPTypeOffer {
		fail(errors.New("invalid video offer"), false, false)
		return
	}
	peer, err := newPreviewPeer(codec)
	if err != nil {
		fail(err, false, true)
		return
	}
	defer peer.Close()
	ready := make(chan struct{})
	var readyOnce sync.Once
	peer.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			readyOnce.Do(func() { close(ready) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			cancel()
		}
	})
	dataReady := make(chan struct{})
	var data *webrtc.DataChannel
	var dataOnce sync.Once
	peer.OnDataChannel(func(channel *webrtc.DataChannel) {
		accepted := false
		if channel.Label() == "video-metadata" {
			dataOnce.Do(func() { data = channel; accepted = true; channel.OnOpen(func() { close(dataReady) }) })
		}
		if !accepted {
			_ = channel.Close()
		}
	})
	track, err := webrtc.NewTrackLocalStaticRTP(previewCodec(codec), "preview", "hdmi")
	if err != nil {
		fail(err, false, true)
		return
	}
	sender, err := peer.AddTrack(track)
	if err != nil {
		fail(err, false, true)
		return
	}
	go func() {
		for {
			if _, _, err := sender.ReadRTCP(); err != nil {
				return
			}
		}
	}()
	if err = peer.SetRemoteDescription(offer); err != nil {
		fail(err, false, true)
		return
	}
	answer, err := peer.CreateAnswer(nil)
	if err != nil {
		fail(err, false, true)
		return
	}
	gathered := webrtc.GatheringCompletePromise(peer)
	if err = peer.SetLocalDescription(answer); err != nil {
		fail(err, false, true)
		return
	}
	select {
	case <-gathered:
	case <-time.After(10 * time.Second):
		fail(errors.New("ICE gathering timed out"), true, false)
		return
	case <-ctx.Done():
		return
	}
	if err = write(peer.LocalDescription()); err != nil {
		return
	}
	ctx = conn.CloseRead(ctx)
	connectTimer := time.NewTimer(15 * time.Second)
	defer connectTimer.Stop()
	for _, signal := range []<-chan struct{}{ready, dataReady} {
		select {
		case <-signal:
		case <-connectTimer.C:
			fail(errors.New("video connection timed out"), true, false)
			return
		case <-ctx.Done():
			return
		}
	}
	service := screenprovider.NewFrameService(s.runtime.ConfigSnapshot().HID.FrameSocketOrDefault())
	sequence := rtp.NewRandomSequencer()
	var payloader rtp.Payloader = &codecs.H264Payloader{}
	stream := service.StreamH264
	if wireless != nil {
		stream = wireless.stream
	} else if codec == "h265" {
		// Send parameter sets individually for decoder interoperability.
		payloader = &codecs.H265Payloader{SkipAggregation: true}
		stream = service.StreamH265
	}
	var random [4]byte
	if _, err = rand.Read(random[:]); err != nil {
		fail(err, false, true)
		return
	}
	base := binary.BigEndian.Uint32(random[:])
	var firstPTS, previousPTS uint64
	started := time.Now()
	frames := 0
	err = stream(ctx, fps, bitrate, func(meta *screenprovider.FrameMetadata, unit []byte) error {
		if previousPTS > 0 && meta.CaptureTSNS <= previousPTS {
			return fmt.Errorf("%w: non-monotonic video timestamp", screenprovider.ErrInvalidVideoFrame)
		}
		if firstPTS == 0 {
			firstPTS = meta.CaptureTSNS
		}
		previousPTS = meta.CaptureTSNS
		elapsed := meta.CaptureTSNS - firstPTS
		timestamp := base + uint32(elapsed/1000000000*90000+elapsed%1000000000*90000/1000000000)
		payloads := payloader.Payload(1188, unit)
		if len(payloads) == 0 {
			return errors.New("empty video frame")
		}
		headers := videoFrameHeaders(meta, len(unit))
		if wireless != nil {
			l := s.link()
			l.mu.Lock()
			if l.adbVideo != wireless {
				l.mu.Unlock()
				return context.Canceled
			}
			// BLE input is authorized against the current full-size Agent
			// snapshot, never against the downscaled encoder dimensions.
			if l.fresh() && l.source == "adb" && (l.meta.Width < l.meta.Height) == (meta.Width < meta.Height) {
				headers.Set("X-Frame-Source-Width", strconv.Itoa(int(l.meta.Width)))
				headers.Set("X-Frame-Source-Height", strconv.Itoa(int(l.meta.Height)))
				headers.Set("X-Frame-Snapshot", strconv.FormatUint(l.meta.Seq, 10))
			}
			l.mu.Unlock()
		} else if control {
			viewOnly := s.runtime.devicePermission.workerActive()
			if viewOnly {
				headers.Set("X-Frame-View-Only", "1")
			}
			if meta.ActiveWidth > 1 && meta.ActiveHeight > 1 &&
				uint64(meta.ActiveX)+uint64(meta.ActiveWidth) <= uint64(meta.Width) &&
				uint64(meta.ActiveY)+uint64(meta.ActiveHeight) <= uint64(meta.Height) {
				headers.Set("X-Frame-Active-X", strconv.FormatUint(uint64(meta.ActiveX), 10))
				headers.Set("X-Frame-Active-Y", strconv.FormatUint(uint64(meta.ActiveY), 10))
				headers.Set("X-Frame-Active-Width", strconv.FormatUint(uint64(meta.ActiveWidth), 10))
				headers.Set("X-Frame-Active-Height", strconv.FormatUint(uint64(meta.ActiveHeight), 10))
				if tools := s.runtime.toolSnapshot(); !viewOnly && tools != nil && tools.touchpadTurn != nil {
					tools.touchpadTurn.observeScreenshot(int(meta.ActiveWidth), int(meta.ActiveHeight))
				}
			}
			if provider, ok := videoControlTouchpad(mnkProviderFromRuntime(s.runtime)); ok {
				headers.Set("X-Frame-Touchpad-Turn", strconv.Itoa(int(provider.TouchpadTurn())))
			}
		}
		values := make(map[string]string, len(headers))
		for name, value := range headers {
			values[strings.ToLower(name)] = value[0]
		}
		if data.BufferedAmount() > 256*1024 {
			return errors.New("video metadata consumer is too slow")
		}
		body, _ := json.Marshal(map[string]any{"rtp_timestamp": timestamp, "headers": values})
		if err := data.SendText(string(body)); err != nil {
			return err
		}
		for index, payload := range payloads {
			packet := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: sequence.NextSequenceNumber(), Timestamp: timestamp, Marker: index == len(payloads)-1}, Payload: payload}
			if err := track.WriteRTP(packet); err != nil {
				return err
			}
		}
		frames++
		return nil
	})
	if s.logger != nil {
		s.logger.Info("%s preview ended: frames=%d elapsed_ms=%d error=%v", codec, frames, time.Since(started).Milliseconds(), err)
	}
	if ctx.Err() == nil {
		invalid := errors.Is(err, screenprovider.ErrInvalidVideoFrame)
		_ = write(map[string]any{"type": "error", "error": fmt.Sprintf("%s preview unavailable: %v", codec, err), "retryable": !invalid, "invalid_frame": invalid, "codec_unavailable": frames == 0 && !invalid})
	}
}
