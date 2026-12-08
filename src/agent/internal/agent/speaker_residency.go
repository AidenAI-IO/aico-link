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
	speakerStartupRetry = 30 * time.Second
)

type speakerHelper struct {
	cmd    *exec.Cmd
	input  *os.File
	output *os.File
	reader *bufio.Reader
	done   chan struct{}
}

func startSpeakerHelper(ctx context.Context, path, model string) (*speakerHelper, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
	// Cancel the readiness read only. A serving process that made it to READY
	// must survive the startup context and any later canceled enrollment.
	stop := context.AfterFunc(ctx, func() {
		_ = helper.output.SetReadDeadline(time.Now())
	})
	ready, err := helper.reader.ReadSlice('\n')
	stop()
	if ctx.Err() != nil {
		_ = cmd.Process.Kill()
		helper.close()
		return nil, ctx.Err()
	}
	if err != nil || string(ready) != "READY\n" {
		helper.close()
		if err == nil {
			err = errors.New("unexpected readiness response")
		}
		return nil, fmt.Errorf("start %s: %w", filepath.Base(path), err)
	}
	return helper, nil
}

func (h *speakerHelper) infer(ctx context.Context, input []byte, outputSize int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(speakerEmbedTimeout)
	if err := h.input.SetWriteDeadline(deadline); err != nil {
		return nil, err
	}
	if err := h.output.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		now := time.Now()
		_ = h.input.SetWriteDeadline(now)
		_ = h.output.SetReadDeadline(now)
	})
	defer stop()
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
	retryAt  time.Time
}

func (m *speakerHelpers) close() {
	m.backbone.close()
	m.tail.close()
	m.backbone, m.tail = nil, nil
}

// warm reports whether the resident pair can serve the request. On startup
// failure, use the lower-memory one-shot commands until the next retry.
func (m *speakerHelpers) warm(ctx context.Context, e *nativeSpeakerEmbedder) bool {
	if ctx.Err() != nil || time.Now().Before(m.retryAt) {
		return false
	}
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
		return true
	}
	var err error
	m.backbone, err = startSpeakerHelper(ctx, filepath.Join(e.toolsDir, "speaker_verify_rknn"),
		filepath.Join(e.modelDir, "eres2net_backbone_rv1106_mmse.rknn"))
	if err == nil {
		m.tail, err = startSpeakerHelper(ctx, filepath.Join(e.toolsDir, "speaker_verify_tail"),
			filepath.Join(e.modelDir, "eres2net_tail.f32"))
	}
	if err != nil {
		m.close()
		if ctx.Err() == nil {
			m.retryAt = time.Now().Add(speakerStartupRetry)
			logging.Warnf("agent", "speaker", "preload speaker model: %v; using one-shot inference", err)
		}
		return false
	}
	return true
}

func (m *speakerHelpers) infer(ctx context.Context, features []byte) ([]byte, error) {
	if len(features) != speakerFeatureBytes {
		return nil, fmt.Errorf("speaker embed: unexpected feature size %d", len(features))
	}
	frames, err := m.backbone.infer(ctx, features, speakerFrameBytes)
	if err == nil {
		var embedding []byte
		embedding, err = m.tail.infer(ctx, frames, speakerEmbeddingDim*4)
		if err == nil {
			return embedding, nil
		}
	}
	if ctx.Err() != nil {
		// An interrupted request can leave either pipe mid-message. Kill
		// both helpers before waiting for them, since one may be stalled.
		_ = m.backbone.cmd.Process.Kill()
		_ = m.tail.cmd.Process.Kill()
		err = ctx.Err()
	}
	m.close()
	return nil, fmt.Errorf("speaker inference: %w", err)
}

// One runtime owns the lifetimes for both enrollment and verification.
// Requests can cancel while waiting. In-flight inference holds the models
// until it finishes or runtime shutdown interrupts it.
type speakerResidency struct {
	classicAvailable atomic.Bool
	initOnce         sync.Once
	closeOnce        sync.Once
	inUse            chan struct{}
	stopping         context.Context
	stop             context.CancelFunc
	embedder         *nativeSpeakerEmbedder
	helpers          speakerHelpers
}

func (m *speakerResidency) init() {
	m.initOnce.Do(func() {
		m.inUse = make(chan struct{}, 1)
		m.stopping, m.stop = context.WithCancel(context.Background())
	})
}

func (m *speakerResidency) lock(ctx context.Context) error {
	m.init()
	select {
	case m.inUse <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-m.stopping.Done():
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
	if m.stopping.Err() != nil {
		return errSpeakerModelsClosed
	}
	return ctx.Err()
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
			m.helpers.warm(m.stopping, e)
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
				m.helpers.retryAt = time.Time{}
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
		m.stop()
		m.inUse <- struct{}{}
		defer m.unlock()
		m.helpers.close()
		m.embedder = nil
	})
}

// StopSpeakerModels interrupts inference before daemon shutdown joins voice
// sessions or waits for configuration reloads that are draining them.
func (r *Runtime) StopSpeakerModels() {
	r.speakerModels.close()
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
	workCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.stopping, cancel)
	defer cancel()
	defer stop()

	active := m.reconcile(e.runtime.ConfigSnapshot())
	if active != nil && active.toolsDir == e.fallback.toolsDir && active.modelDir == e.fallback.modelDir &&
		m.helpers.warm(workCtx, active) {
		defer m.unlock()
		if err := m.check(ctx); err != nil {
			return nil, err
		}
		return active.embed(workCtx, m.stopping, pcm, &m.helpers)
	}
	m.unlock()
	if err := m.check(ctx); err != nil {
		return nil, err
	}
	return e.fallback.embed(workCtx, m.stopping, pcm, nil)
}

func (r *Runtime) NewSpeakerGate(cfg Config) *SpeakerGate {
	gate := NewSpeakerGateFromConfig(cfg)
	gate.Embedder = runtimeSpeakerEmbedder{runtime: r, fallback: gate.Embedder.(*nativeSpeakerEmbedder)}
	return gate
}
