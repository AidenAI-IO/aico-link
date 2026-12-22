package realtimevoice

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"aico-agent/internal/logging"

	"github.com/pion/opus"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// The board encoder emits Annex B constrained baseline, level 4.0. Offer
// only codecs we actually send/receive; a VP8 answer cannot carry this stream.
var liveOpus = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}
var liveH264 = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
	SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e028",
	RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}},
}

type livePeer struct {
	pc             *webrtc.PeerConnection
	data           *webrtc.DataChannel
	audio, video   *webrtc.TrackLocalStaticSample
	info           SessionInfo
	events, output chan Event
	errs           chan error
	done           chan struct{}
	stop           sync.Once
	mic            liveMicrophone
}

// POST creates the session. Unlike the primary WebSocket, the data channel
// never carries session.start, PCM appends or video frames.
func (p OpenAIProvider) openWebRTC(ctx context.Context, endpoint, key string, session map[string]any, translate func([]byte) []Event) (*livePeer, error) {
	engine := &webrtc.MediaEngine{}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: liveOpus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: liveH264, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, err
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	s := &livePeer{
		pc: pc, events: make(chan Event, buffer(p.EventBuffer)), output: make(chan Event, buffer(p.EventBuffer)),
		errs: make(chan error, 1), done: make(chan struct{}),
	}
	if err := s.connect(ctx, endpoint, key, session, translate); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("openai live WebRTC: %w", err)
	}
	encoder, err := opus.NewEncoder(opus.WithChannels(1), opus.WithBitrate(32000))
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	go s.sendMicrophone(encoder)
	return s, nil
}

func (s *livePeer) addTrack(codec webrtc.RTPCodecCapability, id string, direction webrtc.RTPTransceiverDirection) (*webrtc.TrackLocalStaticSample, error) {
	track, err := webrtc.NewTrackLocalStaticSample(codec, id, "aico")
	if err != nil {
		return nil, err
	}
	transceiver, err := s.pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: direction})
	if err != nil {
		return nil, err
	}
	// Read RTCP so Pion's feedback interceptors can service retransmissions.
	go func(sender *webrtc.RTPSender) {
		for {
			if _, _, err := sender.ReadRTCP(); err != nil {
				return
			}
		}
	}(transceiver.Sender())
	return track, nil
}

func (s *livePeer) connect(ctx context.Context, endpoint, key string, session map[string]any, translate func([]byte) []Event) error {
	var err error
	if s.audio, err = s.addTrack(liveOpus, "microphone", webrtc.RTPTransceiverDirectionSendrecv); err != nil {
		return err
	}
	if s.video, err = s.addTrack(liveH264, "screen", webrtc.RTPTransceiverDirectionSendonly); err != nil {
		return err
	}
	if s.data, err = s.pc.CreateDataChannel("oai-events", nil); err != nil {
		return err
	}
	ready := make(chan string, 1)
	s.data.OnMessage(func(msg webrtc.DataChannelMessage) {
		for _, e := range translate(msg.Data) {
			switch e.Kind {
			case EventReady:
				select {
				case ready <- e.SessionID:
				default:
				}
			case EventClosed:
				s.finish(nil)
			case EventError:
				s.finish(e.Error)
			default:
				s.emit(e)
			}
		}
	})
	s.data.OnClose(func() { s.finish(errors.New("openai live: event channel closed")) })
	s.data.OnError(s.finish)
	s.pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed {
			s.finish(errors.New("openai live: WebRTC connection failed"))
		}
	})
	s.pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { s.receiveSpeech(track) })
	offer, err := s.pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(s.pc)
	if err = s.pc.SetLocalDescription(offer); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gathered:
	}
	answer, err := exchangeLiveSDP(ctx, endpoint, key, session, s.pc.LocalDescription().SDP)
	if err != nil {
		return err
	}
	if err = s.pc.SetRemoteDescription(answer); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		if err := <-s.errs; err != nil {
			return err
		}
		return errors.New("closed before session.started")
	case id := <-ready:
		s.info = newPCM16SessionInfo(id, 48000, 24000, Capabilities{
			ServerAuthoritativeTurnDetection: true, ServerAuthoritativeInterruption: true,
			InputTranscriptDisplayOnly: true, CanSendVideo: true,
		})
		return nil
	}
}

func exchangeLiveSDP(ctx context.Context, endpoint, key string, session map[string]any, offer string) (webrtc.SessionDescription, error) {
	var answer webrtc.SessionDescription
	body, err := json.Marshal(map[string]any{"session": session, "transport": map[string]string{"type": "webrtc", "sdp": offer}})
	if err != nil {
		return answer, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return answer, err
	}
	req.Header.Set("Authorization", bearer(key))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return answer, &providerFrameError{status: resp.StatusCode, error: fmt.Errorf("create session: %s", resp.Status)}
	}
	var reply struct{ Transport struct{ Type, SDP string } }
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return answer, err
	}
	if reply.Transport.Type != "webrtc" {
		return answer, errors.New("missing WebRTC answer")
	}
	answer = webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: reply.Transport.SDP}
	parsed, err := answer.Unmarshal()
	if err != nil {
		return answer, err
	}
	for _, section := range parsed.MediaDescriptions {
		if _, ok := section.Attribute("recvonly"); ok && section.MediaName.Media == "video" && section.MediaName.Port.Value != 0 {
			return answer, nil
		}
	}
	return answer, errors.New("server did not accept screen video")
}

func (s *livePeer) Info() SessionInfo     { return s.info }
func (s *livePeer) Events() <-chan Event  { return s.output }
func (s *livePeer) Errors() <-chan error  { return s.errs }
func (s *livePeer) Done() <-chan struct{} { return s.done }

func (s *livePeer) emit(e Event) {
	select {
	case s.events <- e:
	case <-s.done:
	}
}

func (s *livePeer) finish(err error) {
	s.stop.Do(func() {
		if err != nil {
			s.errs <- err
		}
		close(s.errs)
		close(s.done)
	})
}

func (s *livePeer) Close() error {
	s.finish(nil)
	if s.info.ID != "" {
		s.logAudioStats()
	}
	return s.pc.Close()
}

// Read Pion's inbound statistics before Close tears down the RTP receiver.
func (s *livePeer) logAudioStats() {
	s.mic.mu.Lock()
	peak, dropped := s.mic.peak, s.mic.dropped
	s.mic.mu.Unlock()
	logging.Infof("agent", "realtime", "GPT-Live WebRTC microphone: peak_queue_ms=%d dropped_ms=%d",
		peak/liveMicBytesPerMS, dropped/liveMicBytesPerMS)
	for _, stat := range s.pc.GetStats() {
		if audio, ok := stat.(webrtc.InboundRTPStreamStats); ok && audio.Kind == "audio" {
			logging.Infof("agent", "realtime", "GPT-Live WebRTC inbound audio: packets=%d lost=%d jitter_ms=%.1f",
				audio.PacketsReceived, audio.PacketsLost, audio.Jitter*1000)
		}
	}
}

func (s *livePeer) writeJSON(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.data.SendText(string(data))
}

func (s *livePeer) SendVideo(ctx context.Context, unit []byte, duration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return io.ErrClosedPipe
	default:
	}
	return s.video.WriteSample(media.Sample{Data: unit, Duration: duration})
}

const (
	liveMicBytesPerMS = 48000 * 2 / 1000 // mono PCM16
	liveMicFrameBytes = 20 * liveMicBytesPerMS
	liveMicMaxBytes   = 8 * liveMicFrameBytes
)

// Capture and speaker playback share the daemon event loop. Never wait for
// the Opus clock there: drop the oldest samples when capture catches up in
// a burst. Bound by audio duration, not by the device's variable chunk size.
type liveMicrophone struct {
	mu      sync.Mutex
	pcm     bytes.Buffer
	peak    int
	dropped uint64
}

func (s *livePeer) SendAudio(ctx context.Context, pcm []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q := &s.mic
	q.mu.Lock()
	defer q.mu.Unlock()
	select {
	case <-s.done:
		return io.ErrClosedPipe
	default:
	}
	if excess := q.pcm.Len() + len(pcm) - liveMicMaxBytes; excess > 0 {
		// Discard whole samples, including the prefix of an oversized write.
		excess += excess % 2
		q.dropped += uint64(excess)
		queued := min(excess, q.pcm.Len())
		q.pcm.Next(queued)
		pcm = pcm[excess-queued:]
	}
	q.pcm.Write(pcm)
	q.peak = max(q.peak, q.pcm.Len())
	return nil
}

func (q *liveMicrophone) readFrame(frame *[liveMicFrameBytes]byte) {
	q.mu.Lock()
	// Leave any partial sample for the next capture chunk.
	n := copy(frame[:], q.pcm.Next(min(len(frame), q.pcm.Len()&^1)))
	q.mu.Unlock()
	clear(frame[n:])
}

// Encode and send outside the queue lock. Keep Live's input clock running
// through microphone mute or capture stalls, without replaying missed ticks.
func (s *livePeer) sendMicrophone(encoder *opus.Encoder) {
	const interval = 20 * time.Millisecond
	var frame [liveMicFrameBytes]byte
	var packet [1276]byte
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		}
		s.mic.readFrame(&frame)
		size, err := encoder.Encode(frame[:], packet[:])
		if err == nil {
			err = s.audio.WriteSample(media.Sample{Data: packet[:size], Duration: interval})
		}
		if err != nil {
			s.finish(fmt.Errorf("openai live: send microphone: %w", err))
			return
		}
	}
}

func (s *livePeer) receiveSpeech(track *webrtc.TrackRemote) {
	decoder, err := opus.NewDecoderWithOutput(24000, 1)
	if err != nil {
		s.finish(err)
		return
	}
	var samples [24000 * 120 / 1000]int16 // maximum Opus packet duration
	for {
		packet, _, err := track.ReadRTP()
		if err != nil {
			s.finish(fmt.Errorf("openai live: receive speech: %w", err))
			return
		}
		if len(packet.Payload) == 0 {
			continue
		}
		count, err := decoder.DecodeToInt16(packet.Payload, samples[:])
		if err != nil {
			s.finish(fmt.Errorf("openai live: decode speech: %w", err))
			return
		}
		pcm := make([]byte, count*2)
		for i, v := range samples[:count] {
			binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
		}
		s.emit(Event{Kind: EventAudio, PCM: pcm})
	}
}
