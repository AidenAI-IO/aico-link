package agent

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/logging"
)

const (
	defaultUIGroundingHelperPath = "/usr/lib/aico/ui_grounding_helper"
	defaultUIGroundingModelDir   = "/usr/lib/aico/models/ui-detr"
	uiGroundingReadinessTimeout  = 30 * time.Second
	uiGroundingDetectTimeout     = 10 * time.Second
	uiGroundingShutdownTimeout   = 2 * time.Second
	// While UI Grounding is on, the helper stays resident so no grounded
	// screenshot waits for a model load. When it is off, a helper started by an
	// explicit screenshot request exits after this long without a request,
	// releasing its roughly 40 MB of CMA.
	uiGroundingIdleTimeout = 2 * time.Minute
	uiGroundingMaxElements = 50
	// The detector's validated defaults (confidence 0, NMS IoU 0.8) favor
	// recall and leave several near-identical boxes on one control. Marks the
	// model reads must be distinct, so drop low scores and merge boxes that
	// overlap by more than 50%, accepting that a few controls go unmarked.
	uiGroundingConfidence = 0.9
	uiGroundingNMSIoU     = "0.5"
)

// An explicit debug threshold belongs to one capture, never to the resident
// helper or its shared Frame Service socket.
type groundingConfidenceKey struct{}

// uiElementBox is one detected interface component in source image pixels.
type uiElementBox struct {
	X1, Y1, X2, Y2 float64
	Score          float64
}

// uiGrounder detects interface components on a packed RGB888 image.
type uiGrounder interface {
	Detect(ctx context.Context, rgb []byte, width, height int) ([]uiElementBox, error)
}

// helperUIGrounder runs ui_grounding_helper, which keeps the UI-DETR RKNN
// model loaded on the NPU between requests.
type helperUIGrounder struct {
	helperPath  string
	runtimePath string
	modelPath   string
	anchorsPath string
	idleTimeout time.Duration

	// mu serializes helper use: start, detection and shutdown. A start can
	// hold it for the whole model load, so nothing that must stay responsive
	// (config apply, shutdown) waits on it; those use stateMu instead.
	mu                sync.Mutex
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	stdout            *bufio.Reader
	acceptsJPEG       bool
	acceptsConfidence bool
	shared            bool
	waitErr           chan error
	idleTimer         *time.Timer

	// stateMu guards resident and starting, never held across blocking work.
	stateMu sync.Mutex
	// resident keeps the helper loaded with no idle exit, and loads it ahead
	// of the first request. Optional development harnesses set it;
	// the shipped Agent never starts the helper.
	resident bool
	// starting is the helper being started, so SetResident(false) can kill a
	// load in progress instead of waiting for it.
	starting *exec.Cmd
}

// isResident reads the residency setting under stateMu.
func (g *helperUIGrounder) isResident() bool {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.resident
}

// uiGroundingResidency is implemented by grounders that can keep their model
// loaded between requests.
type uiGroundingResidency interface {
	SetResident(resident bool)
}

// setUIGroundingResident keeps the packaged detector loaded for optional
// development harnesses and releases it when they turn residency off. The
// shipped Agent never calls it. It does nothing on a device without the
// detector.
func setUIGroundingResident(resident bool) {
	if grounder, ok := defaultUIGrounder().(uiGroundingResidency); ok {
		grounder.SetResident(resident)
	}
}

// defaultUIGrounder returns the packaged grounder, or nil when the helper or
// its model is not installed (host builds, benchmark containers). Tool sets
// are rebuilt on configuration reload; sharing one grounder keeps a single
// helper, and so a single copy of the model, resident on the NPU.
var defaultUIGrounder = sync.OnceValue(func() uiGrounder {
	grounder := newHelperUIGrounder(defaultUIGroundingHelperPath, defaultUIGroundingModelDir)
	for _, path := range []string{grounder.helperPath, grounder.runtimePath, grounder.modelPath, grounder.anchorsPath} {
		if _, err := os.Stat(path); err != nil {
			return nil
		}
	}
	return grounder
})

// newHelperUIGrounder returns an on-demand grounder for the helper and the
// model files in modelDir; SetResident(true) makes it resident.
func newHelperUIGrounder(helperPath, modelDir string) *helperUIGrounder {
	return &helperUIGrounder{
		helperPath:  helperPath,
		runtimePath: filepath.Join(modelDir, "librknnmrt.so"),
		modelPath:   filepath.Join(modelDir, "model.rknn"),
		anchorsPath: filepath.Join(modelDir, "RK_anchors.txt"),
		idleTimeout: uiGroundingIdleTimeout,
	}
}

// Detect returns the detected components of a width x height RGB888 image in
// its pixels, highest score first. A failure stops the helper; a resident one
// is reloaded in the background.
func (g *helperUIGrounder) Detect(ctx context.Context, rgb []byte, width, height int) ([]uiElementBox, error) {
	if width <= 0 || height <= 0 || len(rgb) != width*height*3 {
		return nil, fmt.Errorf("grounding input must be %dx%d RGB888", width, height)
	}
	return g.detect(ctx, rgb, width, height, false)
}

var errGroundingRGBOnly = errors.New("grounding helper requires RGB")

// Never wait for another inference or a model load before acquiring pixels.
// A cold helper can still start on demand after we have the original JPEG.
func (g *helperUIGrounder) reserveShared(ctx context.Context) (func(bool), bool) {
	if ctx.Err() != nil || !g.mu.TryLock() {
		return nil, false
	}
	if g.cmd == nil || !g.shared {
		g.mu.Unlock()
		return nil, false
	}
	g.stopIdleCloseLocked()
	return func(failed bool) {
		if failed {
			_ = g.closeLocked()
			if g.isResident() {
				go g.warm()
			}
		}
		g.scheduleIdleCloseLocked()
		g.mu.Unlock()
	}, true
}

func (g *helperUIGrounder) detect(ctx context.Context, data []byte, width, height int, jpeg bool) ([]uiElementBox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !g.mu.TryLock() {
		return nil, errors.New("grounding detector busy")
	}
	defer g.mu.Unlock()
	g.stopIdleCloseLocked()
	defer g.scheduleIdleCloseLocked()
	boxes, err := g.detectLocked(ctx, data, width, height, jpeg)
	if err != nil && g.cmd == nil && g.isResident() {
		// The helper was stopped by this failure; load it again in the
		// background so the next grounded screenshot does not wait for it.
		go g.warm()
	}
	return boxes, err
}

// detectLocked sends one request and reads its reply. The caller holds g.mu.
// Any protocol error stops the helper, since the stream is then out of sync.
func (g *helperUIGrounder) detectLocked(ctx context.Context, data []byte, width, height int, jpeg bool) ([]uiElementBox, error) {
	// A request nobody waits for must not reach the helper: its read would
	// time out at once and kill a resident model that then has to reload.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.ensureStartedLocked(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	header := make([]byte, 0, 18)
	if confidence, ok := ctx.Value(groundingConfidenceKey{}).(float32); ok {
		if !g.acceptsConfidence {
			return nil, errors.New("custom confidence requires an updated UI grounding helper")
		}
		header = append(header, 'C')
		header = binary.LittleEndian.AppendUint32(header, math.Float32bits(confidence))
	}
	format := byte('D')
	if jpeg {
		if !g.acceptsJPEG {
			return nil, errGroundingRGBOnly
		}
		format = 'J'
	}
	header = append(header, format)
	header = binary.LittleEndian.AppendUint32(header, uint32(width))
	header = binary.LittleEndian.AppendUint32(header, uint32(height))
	if jpeg {
		header = binary.LittleEndian.AppendUint32(header, uint32(len(data)))
	}
	start := time.Now()
	// The pipe protocol cannot resume after a partial write or reply. Stop
	// this process on cancellation, including while stdin is blocked.
	process := g.cmd.Process
	stop := context.AfterFunc(ctx, func() { _ = process.Kill() })
	defer func() {
		if !stop() {
			// Cancellation can race with a complete reply. Do not advertise a
			// killed helper as ready for the next capture.
			_ = g.closeLocked()
		}
	}()
	if _, err := g.stdin.Write(header); err != nil {
		g.closeLocked()
		return nil, fmt.Errorf("write grounding request: %w", err)
	}
	if _, err := g.stdin.Write(data); err != nil {
		g.closeLocked()
		return nil, fmt.Errorf("write grounding image: %w", err)
	}

	sent := time.Now()
	line, err := readHelperLine(ctx, g.cmd, g.stdout, "read grounding result", uiGroundingDetectTimeout)
	if err != nil {
		g.closeLocked()
		return nil, err
	}
	fields := strings.Fields(line)
	if len(fields) > 0 && fields[0] == "ERR" {
		// An inference failure leaves the NPU context suspect; start over next time.
		g.closeLocked()
		return nil, fmt.Errorf("grounding helper: %s", strings.TrimSpace(strings.TrimPrefix(line, "ERR")))
	}
	if len(fields) < 2 || fields[0] != "OK" {
		g.closeLocked()
		return nil, fmt.Errorf("unexpected grounding helper response %q", strings.TrimSpace(line))
	}
	count, err := strconv.Atoi(fields[1])
	if err != nil || count < 0 || count > uiGroundingMaxElements {
		g.closeLocked()
		return nil, fmt.Errorf("unexpected grounding element count %q", fields[1])
	}
	boxes := make([]uiElementBox, 0, count)
	for i := 0; i < count; i++ {
		line, err := readHelperLine(ctx, g.cmd, g.stdout, "read grounding element", uiGroundingDetectTimeout)
		if err != nil {
			g.closeLocked()
			return nil, err
		}
		box, err := parseUIElementBox(line, width, height)
		if err != nil {
			g.closeLocked()
			return nil, err
		}
		boxes = append(boxes, box)
	}
	if len(fields) >= 3 {
		if inference, err := strconv.ParseFloat(fields[2], 64); err == nil {
			logging.Infof("agent", "ui_grounding", "detector_timing: format=%c bytes=%d send_ms=%d inference_ms=%.2f total_ms=%d boxes=%d",
				format, len(data), sent.Sub(start).Milliseconds(), inference, time.Since(start).Milliseconds(), count)
		}
	}
	return boxes, nil
}

// parseUIElementBox parses one "x1 y1 x2 y2 score" line and rejects a box
// outside the width x height image.
func parseUIElementBox(line string, width, height int) (uiElementBox, error) {
	fields := strings.Fields(line)
	if len(fields) != 5 {
		return uiElementBox{}, fmt.Errorf("unexpected grounding element %q", strings.TrimSpace(line))
	}
	var values [5]float64
	for i, field := range fields {
		value, err := strconv.ParseFloat(field, 64)
		if err != nil {
			return uiElementBox{}, fmt.Errorf("parse grounding element %q: %w", strings.TrimSpace(line), err)
		}
		values[i] = value
	}
	box := uiElementBox{X1: values[0], Y1: values[1], X2: values[2], Y2: values[3], Score: values[4]}
	if !(box.X1 >= 0 && box.X1 <= box.X2 && box.X2 <= float64(width) &&
		box.Y1 >= 0 && box.Y1 <= box.Y2 && box.Y2 <= float64(height)) {
		return uiElementBox{}, fmt.Errorf("grounding element %q is outside the %dx%d image", strings.TrimSpace(line), width, height)
	}
	return box, nil
}

// ensureStartedLocked starts the helper unless it is running and waits for
// READY, which includes the model load. The caller holds g.mu. The process is
// recorded in g.starting meanwhile, so SetResident(false) can abort the load.
func (g *helperUIGrounder) ensureStartedLocked(ctx context.Context) error {
	if g.cmd != nil {
		return nil
	}
	cmd := exec.Command(g.helperPath, "--runtime", g.runtimePath, "--model", g.modelPath, "--anchors", g.anchorsPath,
		"--confidence", strconv.FormatFloat(uiGroundingConfidence, 'f', -1, 64), "--nms-iou", uiGroundingNMSIoU)
	if g.helperPath == defaultUIGroundingHelperPath {
		cmd.Env = append(os.Environ(), "AICO_GROUNDING_SHARE=1")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open grounding helper stdin: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open grounding helper stdout: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open grounding helper stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start grounding helper %q: %w", g.helperPath, err)
	}
	g.stateMu.Lock()
	g.starting = cmd
	g.stateMu.Unlock()
	defer func() {
		g.stateMu.Lock()
		g.starting = nil
		g.stateMu.Unlock()
	}()
	go logUIGroundingHelperStderr(stderrPipe)

	reader := bufio.NewReader(stdoutPipe)
	line, err := readHelperLine(ctx, cmd, reader, "wait for grounding helper readiness", uiGroundingReadinessTimeout)
	if err != nil {
		_ = stdin.Close()
		_ = terminateCommand(cmd)
		return err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "READY") {
		_ = stdin.Close()
		_ = terminateCommand(cmd)
		if strings.HasPrefix(line, "ERR ") {
			return fmt.Errorf("grounding helper: %s", strings.TrimPrefix(line, "ERR "))
		}
		return fmt.Errorf("unexpected grounding helper readiness response %q", line)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	g.cmd, g.stdin, g.stdout, g.waitErr = cmd, stdin, reader, waitErr
	g.acceptsJPEG = strings.HasSuffix(line, " JPEG")
	g.acceptsConfidence = strings.Contains(line, " CONFIDENCE ")
	g.shared = strings.HasSuffix(line, " SHARED JPEG")
	return nil
}

// SetResident switches between a resident helper, loaded now and kept until
// the setting changes, and an on-demand one that exits when idle. It never
// waits for a model load or a detection: config apply and shutdown call it.
func (g *helperUIGrounder) SetResident(resident bool) {
	if g == nil {
		return
	}
	g.stateMu.Lock()
	changed := g.resident != resident
	g.resident = resident
	starting := g.starting
	g.stateMu.Unlock()
	if resident {
		go g.warm()
		return
	}
	if !changed {
		return
	}
	// Release the model's CMA as soon as grounding is turned off: abort a
	// load in progress, then stop a loaded helper once its current request,
	// if any, finishes.
	if starting != nil && starting.Process != nil {
		_ = starting.Process.Kill()
	}
	go g.releaseIfNotResident()
}

// releaseIfNotResident stops the helper after the current request, if any,
// unless residency was turned back on in the meantime.
func (g *helperUIGrounder) releaseIfNotResident() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.isResident() {
		return
	}
	g.stopIdleCloseLocked()
	_ = g.closeLocked()
}

// warm loads the helper ahead of the first request while resident.
func (g *helperUIGrounder) warm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.isResident() {
		return
	}
	g.stopIdleCloseLocked()
	if err := g.ensureStartedLocked(context.Background()); err != nil {
		logging.Warnf("agent", "ui_grounding", "preload grounding helper: %v", err)
		return
	}
	// Residency may have been turned off while the model loaded.
	if !g.isResident() {
		_ = g.closeLocked()
	}
}

// scheduleIdleCloseLocked arms the idle exit of an on-demand helper. A
// resident helper has none. The caller holds g.mu.
func (g *helperUIGrounder) scheduleIdleCloseLocked() {
	if g.cmd == nil || g.idleTimeout <= 0 || g.isResident() {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(g.idleTimeout, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		// A stopped callback may still be waiting for mu when a new
		// detection completes or residency is enabled.
		if g.idleTimer == timer && !g.isResident() {
			g.idleTimer = nil
			_ = g.closeLocked()
		}
	})
	g.idleTimer = timer
}

func (g *helperUIGrounder) stopIdleCloseLocked() {
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
}

// Close stops the helper process, if running.
func (g *helperUIGrounder) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopIdleCloseLocked()
	return g.closeLocked()
}

// closeLocked asks the helper to exit and kills it if it does not within
// uiGroundingShutdownTimeout. The caller holds g.mu.
func (g *helperUIGrounder) closeLocked() error {
	if g.cmd == nil {
		return nil
	}
	_, writeErr := g.stdin.Write([]byte{'Q'})
	_ = g.stdin.Close()
	cmd, done := g.cmd, g.waitErr
	g.cmd, g.stdin, g.stdout, g.waitErr = nil, nil, nil, nil

	timer := time.NewTimer(uiGroundingShutdownTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return errors.Join(writeErr, err)
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return errors.New("grounding helper shutdown timed out")
	}
}

// logUIGroundingHelperStderr forwards the helper's diagnostics, such as model
// load retries, to the Agent log.
func logUIGroundingHelperStderr(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			if strings.HasPrefix(line, "grounding_timing: ") {
				logging.Infof("agent", "ui_grounding", "%s", line)
				continue
			}
			logging.Warnf("agent", "ui_grounding", "helper stderr: %s", line)
		}
	}
}
