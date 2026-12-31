package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The worker runs the firmware Silero and the single-pass decoder in one
// process. Go owns the speech policy, speaker gate, Smart Turn and barge-in.
// No speculative text is published before admission.
const (
	classicFirstSamples = 25 * sileroVADFrameSamples // 800 ms including lookahead
	classicStepSamples  = 20 * sileroVADFrameSamples // 640 ms
	classicMaxSamples   = 30 * sileroVADSampleRate
	classicBatchFrames  = 2
)

type classicASR struct {
	// A view into the current VAD buffer, valid until the next reset.
	prefix []int16
}

func (d *AudioDialog) classicScorer() *helperVADScorer {
	if d.vad != nil {
		if s, ok := d.vad.scorer.(*helperVADScorer); ok && s.classic != nil {
			return s
		}
	}
	return nil
}

// Listening can group two Silero frames per round trip. Monitoring for
// interruption still scores individual frames for the sustain counter.
func (d *AudioDialog) VADBatchFrames() int {
	if d.classicScorer() != nil {
		return classicBatchFrames
	}
	return 1
}

func (d *AudioDialog) ProcessVADBatch(samples []int16) ([]int16, error) {
	s := d.classicScorer()
	if s == nil {
		return d.vad.Process(samples)
	}
	scores, err := s.scoreBatch(samples)
	if err != nil {
		d.vad.lastErr = err
		return nil, err
	}
	for i := 0; len(samples) > 0; i++ {
		utterance, err := d.vad.processScore(samples[:sileroVADFrameSamples], scores[i])
		if err != nil || utterance != nil {
			return utterance, err
		}
		// Thirty seconds is not a whole number of Silero frames. End
		// before another batch (or a manual-stop tail) could overflow.
		if len(d.vad.speechBuf)+classicBatchFrames*sileroVADFrameSamples > classicMaxSamples {
			return d.vad.finishUtterance(), nil
		}
		samples = samples[sileroVADFrameSamples:]
	}
	if speech := d.vad.ConfirmedSpeech(); len(speech) >= classicFirstSamples {
		return nil, s.advanceASR(speech)
	}
	return nil, nil
}

// Classic packets use little-endian PCM16 and float32. There is exactly one
// command writer and one reply reader, protected by helperVADScorer.mu.
func (s *helperVADScorer) classicWrite(header []byte, pcm []int16, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	in, ok := s.stdin.(*os.File)
	if !ok || s.outPipe == nil {
		return errors.New("tinyasr: expected pollable pipes")
	}
	if err := in.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := s.outPipe.SetReadDeadline(deadline); err != nil {
		return err
	}
	n := len(header) + len(pcm)*2
	buf := s.frame
	if cap(buf) < n {
		buf = make([]byte, n)
		if n <= 2+classicBatchFrames*sileroVADFrameSamples*2 {
			s.frame = buf
		}
	}
	buf = buf[:n]
	copy(buf, header)
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(buf[len(header)+2*i:], uint16(sample))
	}
	_, err := in.Write(buf)
	return err
}

func (s *helperVADScorer) scoreBatch(pcm []int16) (scores [classicBatchFrames]float64, err error) {
	n := len(pcm) / sileroVADFrameSamples
	if n < 1 || n > len(scores) || len(pcm)%sileroVADFrameSamples != 0 {
		return scores, errors.New("tinyasr: invalid Silero batch")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.clearExitedLocked() {
		// A replacement has no Silero history. Ask the listening loop to
		// reset its corresponding endpoint state before scoring more PCM.
		s.classic.prefix = nil
		return scores, errors.New("tinyasr: worker exited during capture")
	}
	if err = s.ensureStarted(); err != nil {
		return scores, err
	}
	var raw [classicBatchFrames * 4]byte
	if err = s.classicWrite([]byte{'V', byte(n)}, pcm, vadHelperProtocolTimeout); err == nil {
		_, err = io.ReadFull(s.stdout, raw[:4*n])
	}
	if err != nil {
		s.stopAfterProtocolError()
		return scores, fmt.Errorf("tinyasr: VAD exchange: %w", err)
	}
	for i := 0; i < n; i++ {
		p := math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		if !(p >= 0 && p <= 1) {
			s.stopAfterProtocolError()
			return scores, errors.New("tinyasr: invalid VAD probability")
		}
		scores[i] = float64(p)
	}
	return scores, nil
}

func (s *helperVADScorer) advanceASR(speech []int16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(speech) - len(s.classic.prefix)
	if n < classicStepSamples {
		return nil
	}
	// Refer to the trailing samples already scored by Silero. A has no
	// response: decoding overlaps subsequent VAD requests.
	header := [5]byte{'A'}
	binary.LittleEndian.PutUint32(header[1:], uint32(n))
	if err := s.classicWrite(header[:], nil, vadHelperProtocolTimeout); err != nil {
		s.stopAfterProtocolError()
		return fmt.Errorf("tinyasr: enqueue speech: %w", err)
	}
	s.classic.prefix = speech
	return nil
}

func (s *helperVADScorer) finishASR(pcm []int16) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(pcm) == 0 || len(pcm) > classicMaxSamples {
		return "", errors.New("tinyasr: expected a nonempty utterance of at most 30 seconds")
	}
	if err := s.ensureStarted(); err != nil {
		return "", err
	}
	prefix := s.classic.prefix
	s.classic.prefix = nil
	if len(prefix) > len(pcm) || !slices.Equal(prefix, pcm[:len(prefix)]) {
		s.stopAfterProtocolError()
		return "", errors.New("tinyasr: utterance does not match the active stream")
	}
	pcm = pcm[len(prefix):]
	header := [5]byte{'F'}
	binary.LittleEndian.PutUint32(header[1:], uint32(len(pcm)))
	err := s.classicWrite(header[:], pcm, time.Minute)
	var size uint32
	if err == nil {
		err = binary.Read(s.stdout, binary.LittleEndian, &size)
	}
	if err == nil && size > 1<<20 {
		err = errors.New("oversized transcript")
	}
	var text []byte
	if err == nil {
		text = make([]byte, size)
		_, err = io.ReadFull(s.stdout, text)
	}
	if err == nil && !utf8.Valid(text) {
		err = errors.New("invalid UTF-8")
	}
	if err != nil {
		s.stopAfterProtocolError()
		return "", fmt.Errorf("tinyasr: invalid final reply: %w", err)
	}
	return strings.TrimSpace(string(text)), nil
}
