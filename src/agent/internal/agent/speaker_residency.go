package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"aico-agent/internal/logging"
)

var errSpeakerModelsClosed = errors.New("speaker model service is closed")

const (
	speakerFeatureBytes = 80 * 200 * 4
	speakerFrameBytes   = 512 * 10 * 25 * 4
)

type speakerHelper struct {
	cmd    *exec.Cmd
	input  *os.File
	output *os.File
	reader *bufio.Reader
	done   chan struct{}
}

func startSpeakerHelper(path, model string) (*speakerHelper, error) {
	cmd := exec.Command(path, "--serve", model)
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Dir(path)+speakerLDPathSuffix())
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	helper := &speakerHelper{cmd: cmd, input: stdin.(*os.File), output: stdout.(*os.File),
		reader: bufio.NewReader(stdout), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(helper.done)
	}()
	if err := helper.output.SetReadDeadline(time.Now().Add(speakerEmbedTimeout)); err != nil {
		helper.close()
		return nil, err
	}
	ready, err := helper.reader.ReadSlice('\n')
	if err != nil || string(ready) != "READY\n" {
		helper.close()
		if err == nil {
			err = errors.New("unexpected readiness response")
		}
		return nil, fmt.Errorf("start %s: %w", filepath.Base(path), err)
	}
	return helper, nil
}

func (h *speakerHelper) infer(input []byte, outputSize int) ([]byte, error) {
	deadline := time.Now().Add(speakerEmbedTimeout)
	if err := h.input.SetWriteDeadline(deadline); err != nil {
		return nil, err
	}
	if err := h.output.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := h.input.Write([]byte{'I'}); err != nil {
		return nil, err
	}
	if _, err := h.input.Write(input); err != nil {
		return nil, err
	}
	output := make([]byte, outputSize)
	_, err := io.ReadFull(h.reader, output)
	return output, err
}

func (h *speakerHelper) close() {
	if h == nil {
		return
	}
	_ = h.input.Close()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-h.done:
	case <-timer.C:
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}

type speakerHelpers struct {
	backbone *speakerHelper
	tail     *speakerHelper
}

func (m *speakerHelpers) close() {
	m.backbone.close()
	m.tail.close()
	m.backbone, m.tail = nil, nil
}

func (m *speakerHelpers) warm(e *nativeSpeakerEmbedder) error {
	for _, h := range []*speakerHelper{m.backbone, m.tail} {
		if h != nil {
			select {
			case <-h.done:
				m.close()
			default:
			}
		}
	}
	if m.backbone != nil {
		return nil
	}
	var err error
	m.backbone, err = startSpeakerHelper(filepath.Join(e.toolsDir, "speaker_verify_rknn"),
		filepath.Join(e.modelDir, "eres2net_backbone_rv1106_mmse.rknn"))
	if err != nil {
		return err
	}
	m.tail, err = startSpeakerHelper(filepath.Join(e.toolsDir, "speaker_verify_tail"),
		filepath.Join(e.modelDir, "eres2net_tail.f32"))
	if err != nil {
		m.close()
	}
	return err
}

func (m *speakerHelpers) infer(e *nativeSpeakerEmbedder, features []byte) ([]byte, error) {
	if len(features) != speakerFeatureBytes {
		return nil, fmt.Errorf("speaker embed: unexpected feature size %d", len(features))
	}
	if err := m.warm(e); err != nil {
		return nil, err
	}
	frames, err := m.backbone.infer(features, speakerFrameBytes)
	if err == nil {
		var embedding []byte
		embedding, err = m.tail.infer(frames, speakerEmbeddingDim*4)
		if err == nil {
			return embedding, nil
		}
	}
	m.close()
	return nil, fmt.Errorf("speaker inference: %w", err)
}

// One runtime owns the lifetimes for both enrollment and verification.
// A request can cancel while waiting for the models. Once it starts inference,
// it owns the model until that inference finishes.
type speakerResidency struct {
	classicAvailable atomic.Bool
	initOnce         sync.Once
	closeOnce        sync.Once
	inUse            chan struct{}
	stopping         chan struct{}
	embedder         *nativeSpeakerEmbedder
	helpers          speakerHelpers
}

func (m *speakerResidency) init() {
	m.initOnce.Do(func() {
		m.inUse = make(chan struct{}, 1)
		m.stopping = make(chan struct{})
	})
}

func (m *speakerResidency) lock(ctx context.Context) error {
	m.init()
	select {
	case m.inUse <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-m.stopping:
		return errSpeakerModelsClosed
	}
	// A ready slot can win the select even after cancellation or shutdown.
	if err := m.check(ctx); err != nil {
		m.unlock()
		return err
	}
	return nil
}

func (m *speakerResidency) check(ctx context.Context) error {
	select {
	case <-m.stopping:
		return errSpeakerModelsClosed
	default:
		return ctx.Err()
	}
}

func (m *speakerResidency) unlock() { <-m.inUse }

func (r *Runtime) SetClassicSpeakerAvailable(available bool) {
	r.speakerModels.classicAvailable.Store(available)
	r.refreshSpeakerModels()
}

func (r *Runtime) refreshSpeakerModels() {
	go func() {
		m := &r.speakerModels
		if err := m.lock(context.Background()); err != nil {
			return
		}
		defer m.unlock()
		if e := m.reconcile(r.ConfigSnapshot()); e != nil {
			if m.check(context.Background()) != nil {
				return
			}
			if err := m.helpers.warm(e); err != nil {
				logging.Warnf("agent", "speaker", "preload speaker model: %v", err)
			}
		}
	}()
}

// reconcile is called with the residency lock held.
func (m *speakerResidency) reconcile(cfg Config) *nativeSpeakerEmbedder {
	if m.classicAvailable.Load() && cfg.InputModeOrDefault() == "stt" &&
		cfg.VoiceSpeakerGateEnabledOrDefault() {
		gate := NewSpeakerGateFromConfig(cfg)
		e := gate.Embedder.(*nativeSpeakerEmbedder)
		// Custom executables may implement only the original one-shot CLI.
		if e.toolsDir == defaultSpeakerToolsDir {
			owner, err := gate.Store.LoadOwner()
			if err == nil && owner != nil {
				if m.embedder != nil && m.embedder.modelDir == e.modelDir {
					return m.embedder
				}
				m.helpers.close()
				m.embedder = e
				return e
			}
		}
	}
	m.helpers.close()
	m.embedder = nil
	return nil
}

func (m *speakerResidency) close() {
	m.closeOnce.Do(func() {
		m.init()
		close(m.stopping)
		m.inUse <- struct{}{}
		defer m.unlock()
		m.helpers.close()
		m.embedder = nil
	})
}

type runtimeSpeakerEmbedder struct {
	runtime  *Runtime
	fallback *nativeSpeakerEmbedder
}

func (e runtimeSpeakerEmbedder) Embed(pcm []int16) ([]float32, error) {
	return e.embedContext(context.Background(), pcm)
}

func (e runtimeSpeakerEmbedder) embedContext(ctx context.Context, pcm []int16) ([]float32, error) {
	m := &e.runtime.speakerModels
	if err := m.lock(ctx); err != nil {
		return nil, err
	}
	active := m.reconcile(e.runtime.ConfigSnapshot())
	if err := m.check(ctx); err != nil {
		m.unlock()
		return nil, err
	}
	if active != nil && active.toolsDir == e.fallback.toolsDir && active.modelDir == e.fallback.modelDir {
		defer m.unlock()
		return active.embed(pcm, &m.helpers)
	}
	m.unlock()
	return e.fallback.Embed(pcm)
}

func (r *Runtime) NewSpeakerGate(cfg Config) *SpeakerGate {
	gate := NewSpeakerGateFromConfig(cfg)
	gate.Embedder = runtimeSpeakerEmbedder{runtime: r, fallback: gate.Embedder.(*nativeSpeakerEmbedder)}
	return gate
}
