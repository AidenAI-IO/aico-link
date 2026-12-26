package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"aico-agent/internal/devicecli"
	"aico-agent/internal/logging"
	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

type deviceCLIRuntimeKey struct{}
type deviceCLICaptureKey struct{}
type deviceCLIActivityKey struct{}
type deterministicStepKey struct{}

type deviceCLIToolEvidence struct {
	Tool          string         `json:"tool"`
	Input         map[string]any `json:"input"`
	IsError       bool           `json:"is_error"`
	DurationMs    *int64         `json:"duration_ms,omitempty"`
	NotDispatched bool           `json:"not_dispatched,omitempty"`
	ErrorCode     string         `json:"error_code,omitempty"`
}

func (call deviceCLIToolEvidence) dispatchedUIAction() bool {
	if call.NotDispatched || !builtInToolSpecMetadata[call.Tool].UIOperation {
		return false
	}
	if call.Tool == "screenshot" || call.Tool == "wait_for_stable_screen" {
		return false
	}
	// Confirming a turn changes the controller mapping without sending input.
	return call.Tool != "touch_gesture" || call.Input["type"] != touchpadOrientationSetType
}

const maxDeviceCLIActions = 64

type deviceCLIFocusHintKey struct{}

// deviceCLIFocusHintValue is the field location handed to enter_text.
type deviceCLIFocusHintValue struct {
	point *focusPointArgs
	// tappedNow marks the tap of this type --at command. Only that point may be
	// tapped again, after a Bridge app switch drops focus; an earlier point only
	// locates the field for verification.
	tappedNow bool
}

const (
	// A tapped field stays the presumed typing target across shell calls for
	// this long; any other UI action, App data command, or new tap clears it
	// sooner. It is a verification hint, never a tap target.
	deviceCLIFocusTTL = 30 * time.Second
	// Typing right after a tap waits for the field to settle. A visible change
	// such as a keyboard animation ends the wait once the screen is stable; if
	// nothing changed yet, wait at least the quiet minimum after the tap, for a
	// keyboard that appears late. Neither exceeds the cap after the tap.
	deviceCLITypeSettleCap   = time.Second
	deviceCLITypeSettleQuiet = 500 * time.Millisecond
)

// deviceCLIFocusMemory carries the last tapped point between shell calls.
type deviceCLIFocusMemory struct {
	mu    sync.Mutex
	point *focusPointArgs
	at    time.Time
}

// load returns the remembered point with the time of its tap.
func (m *deviceCLIFocusMemory) load() (*focusPointArgs, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.point == nil || time.Since(m.at) > deviceCLIFocusTTL {
		return nil, time.Time{}
	}
	point := *m.point
	return &point, m.at
}

// store keeps point with the time of its tap, so a long shell does not extend
// its lifetime.
func (m *deviceCLIFocusMemory) store(point *focusPointArgs, tappedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.point, m.at = point, tappedAt
}

// deviceCLIFocusHint returns the field a Device CLI shell tapped before typing.
// enter_text uses it to verify the field without tapping it again.
func deviceCLIFocusHint(ctx context.Context) *focusPointArgs {
	value, _ := ctx.Value(deviceCLIFocusHintKey{}).(deviceCLIFocusHintValue)
	if value.point == nil {
		return nil
	}
	hint := *value.point
	hint.alreadyFocused = true
	hint.refocusable = value.tappedNow
	return &hint
}

type deviceCLICapture struct {
	progress          deviceCLIProgress
	changeWait        *changeWaitResult // only when the last command was wait --change
	calls             []deviceCLIToolEvidence
	directOutput      string // result of a direct single device-cli command
	launchUnconfirmed bool   // iOS URL-scheme open_app did not background the companion app
	deferObservation  bool   // foreground shell, not standalone HTTP
	needsScreenshot   bool
	keyError          *ToolError // first failed key request, even if shell masks its exit status
	permissionError   *ToolError // permission denial must survive a masked shell exit
	guardDimensions   [2]int     // screenshot orientation used for coordinates in this shell
	frame             visualScreenshotObservation
	drag              compositeDrag
	activityReported  bool
	activitySucceeded bool
	focus             *focusPointArgs // last tapped field, if no UI action followed
	focusAt           time.Time       // when focus was tapped; it expires after deviceCLIFocusTTL
	focusTappedAt     time.Time       // set while the previous action in this shell was that tap
	focusChanged      bool
	lookEvidence      []int            // indexes of look screenshot evidence, settled by the final capture
	zoom              *image.Rectangle // look --region: attach a detail crop of the final frame
	zoomFrame         deviceCLIZoom
	turnCheckPoint    *touchGesturePostMarkerInfo // successful landscape check to mark on the final frame
}

func (c *deviceCLICapture) setFocus(point *focusPointArgs) {
	c.focus, c.focusAt, c.focusChanged = point, time.Now(), true
}

// currentFocus returns the tapped field while it is within its lifetime.
func (c *deviceCLICapture) currentFocus() *focusPointArgs {
	if c.focus == nil || time.Since(c.focusAt) > deviceCLIFocusTTL {
		return nil
	}
	return c.focus
}

// trackFocus keeps the tapped field only until another action may move focus.
func (c *deviceCLICapture) trackFocus(call devicecli.Call, result ToolInvokeResponse, err error) {
	succeeded := err == nil && !result.IsError
	switch {
	case call.Tool == "touch_gesture" && call.Input["type"] == "tap":
		point, ok := call.Input["point"].(map[string]int)
		if !succeeded || !ok {
			c.setFocus(nil)
			c.focusTappedAt = time.Time{}
			return
		}
		c.setFocus(&focusPointArgs{X: float64(point["x"]), Y: float64(point["y"])})
		c.focusTappedAt = time.Now()
	case call.Tool == "enter_text":
		c.focusTappedAt = time.Time{}
	case call.Tool == "screenshot":
	default:
		// Includes App data commands, which may switch to the companion app.
		c.setFocus(nil)
		c.focusTappedAt = time.Time{}
	}
}

// settleForTyping waits for focus effects such as a keyboard animation after
// the tap at tappedAt, within deviceCLITypeSettleCap of that tap.
func (c *deviceCLICapture) settleForTyping(ctx context.Context, s *Server) {
	c.reportScreenWait(ctx)
	tappedAt := c.focusTappedAt
	c.focusTappedAt = time.Time{}
	waitCtx, cancel := context.WithDeadline(ctx, tappedAt.Add(deviceCLITypeSettleCap))
	defer cancel()
	changed := false
	if remaining := time.Until(tappedAt.Add(deviceCLITypeSettleCap)); remaining > 0 {
		result, err := invokeDeviceHTTP(waitCtx, s, devicecli.Call{
			Tool: "wait_for_stable_screen", Input: map[string]any{"timeout_ms": remaining.Milliseconds()},
		})
		var observed struct {
			Stable         bool  `json:"stable"`
			FramesDiffered *bool `json:"frames_differed"`
		}
		if err == nil && !result.IsError && json.Unmarshal([]byte(result.Output), &observed) == nil {
			changed = observed.Stable && observed.FramesDiffered != nil && *observed.FramesDiffered
		}
	}
	if changed {
		return
	}
	if wait := time.Until(tappedAt.Add(deviceCLITypeSettleQuiet)); wait > 0 {
		_ = sleepWithContext(waitCtx, wait)
	}
}

// Prefer the installed sibling on native launches; otherwise use the image PATH.
func deviceCLIPath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Dir(exe)
	name := "device-cli"
	if strings.HasSuffix(exe, ".exe") {
		name += ".exe"
	}
	if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
		return dir
	}
	return ""
}

// Both the scoped HTTP client and direct single commands use the same lease,
// orientation guard, focus tracking and error bookkeeping.
func (capture *deviceCLICapture) beginShell(r *Runtime) {
	capture.deferObservation = true
	if width, height, ok := r.screenState.ScreenshotDimensions(); ok {
		capture.guardDimensions = [2]int{width, height}
	}
	capture.focus, capture.focusAt = r.deviceCLIFocus.load()
}

func (capture *deviceCLICapture) command(ctx context.Context, s *Server, args []string) ToolInvokeResponse {
	if err := ctx.Err(); err != nil {
		return ToolInvokeResponse{IsError: true, Error: err.Error()}
	}
	if lease, ok := ctx.Value(classicDeviceLeaseKey{}).(*classicDeviceLease); ok && capture.permissionError == nil {
		capture.permissionError = lease.enter()
	}
	var response ToolInvokeResponse
	if denied := capture.permissionError; denied != nil {
		response = ToolInvokeResponse{IsError: true, Error: denied.Message, ToolError: denied}
	} else {
		result, err := executeDeviceCLI(ctx, s, args, capture)
		response = result
		if err != nil {
			response = ToolInvokeResponse{IsError: true, Error: err.Error()}
		}
	}
	if len(args) > 0 && args[0] == "key" && response.IsError && capture.keyError == nil {
		capture.keyError = response.ToolError
		if capture.keyError == nil {
			capture.keyError = NewToolError(CodeToolExecutionFailed, response.Error)
		}
	}
	return response
}

// A foreground shell owns a short-lived HTTP endpoint. The normal tool handler
// performs validation and execution, but the endpoint accepts only CLI commands
// associated with this shell, not arbitrary tool names or caller-supplied frames.
func openDeviceCLIScope(ctx context.Context, r *Runtime, capture *deviceCLICapture) (url, token string, closeScope func(), err error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	capture.beginShell(r)
	token = uuid.NewString()
	toolServer := &Server{runtime: r, logger: r.logger}
	scopeCtx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	closed := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/command" || req.Header.Get("Authorization") != "Bearer "+token {
			http.NotFound(w, req)
			return
		}
		var args []string
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 128<<10)).Decode(&args); err != nil {
			http.Error(w, "invalid CLI arguments", 400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if closed || scopeCtx.Err() != nil {
			http.Error(w, "shell ended", 410)
			return
		}
		callCtx, stop := context.WithCancel(scopeCtx)
		defer stop()
		stopOnDisconnect := context.AfterFunc(req.Context(), stop)
		defer stopOnDisconnect()
		response := capture.command(callCtx, toolServer, args)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	return "http://" + listener.Addr().String(), token, func() { cancel(); _ = srv.Close(); mu.Lock(); closed = true; mu.Unlock() }, nil
}

// handleDeviceCLIDrag keeps both phases and their cleanup on the controller,
// even when the standalone CLI disconnects between starting and releasing.
func (s *Server) handleDeviceCLIDrag(w http.ResponseWriter, req *http.Request) {
	s.handleStandaloneDeviceCLI(w, req, func(args []string) bool {
		return len(args) == 5 && args[0] == "drag" || len(args) == 3 && args[0] == "drag-start"
	}, "Expected drag X1 Y1 X2 Y2 or drag-start X Y")
}

// handleDeviceCLIType runs type --at with the same tap, settle, and field hint
// as a foreground shell, instead of enter_text's fixed focus delay.
func (s *Server) handleDeviceCLIType(w http.ResponseWriter, req *http.Request) {
	s.handleStandaloneDeviceCLI(w, req, func(args []string) bool {
		return len(args) == 5 && args[0] == "type" && args[1] == "--at"
	}, "Expected type --at X Y TEXT")
}

func (s *Server) handleDeviceCLIApp(w http.ResponseWriter, req *http.Request) {
	s.handleStandaloneDeviceCLI(w, req, func(args []string) bool {
		return len(args) >= 2 && args[0] == "app"
	}, "Expected an app command")
}

func (s *Server) handleDeviceCLIWait(w http.ResponseWriter, req *http.Request) {
	s.handleStandaloneDeviceCLI(w, req, func(args []string) bool {
		return len(args) >= 2 && args[0] == "wait" && args[1] == "--change"
	}, "Expected wait --change [milliseconds]")
}

func (s *Server) handleStandaloneDeviceCLI(w http.ResponseWriter, req *http.Request, accepts func([]string) bool, usage string) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var originGuard http.CrossOriginProtection
	if err := originGuard.Check(req); err != nil {
		http.Error(w, "Cross-origin writes are not allowed", http.StatusForbidden)
		return
	}
	var args []string
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 128<<10)).Decode(&args); err != nil || !accepts(args) {
		http.Error(w, usage, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), httpToolExecutionTimeout)
	defer cancel()
	result, err := executeDeviceCLI(ctx, s, args, &deviceCLICapture{})
	if err != nil {
		result = ToolInvokeResponse{IsError: true, Error: err.Error()}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type compositeDragKey struct{}
type compositeDrag struct{ release func(context.Context) error }

func (d *compositeDrag) cleanup(ctx context.Context) {
	if d.release == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := d.release(cleanupCtx); err != nil {
		logging.Warnf("agent", "device_cli", "drag cleanup failed: %v", err)
	}
}

func executeDeviceCLI(ctx context.Context, s *Server, args []string, capture *deviceCLICapture) (ToolInvokeResponse, error) {
	capture.changeWait = nil
	if len(args) > 0 && args[0] == "wait" {
		opts, err := devicecli.ParseWaitOptions(args[1:])
		if err != nil {
			err = devicecli.WithUsage(args, err)
			return ToolInvokeResponse{IsError: true, Error: err.Error(), ToolError: NewToolError(CodeInvalidArguments, err.Error())}, nil
		}
		if len(capture.calls) >= maxDeviceCLIActions {
			return ToolInvokeResponse{}, fmt.Errorf("device-cli action limit per shell reached; continue in a new shell call")
		}
		capture.reportScreenWait(ctx)
		input := map[string]any{"milliseconds": opts.Duration.Milliseconds()}
		var output string
		if opts.Change {
			result, err := capture.waitForChange(ctx, s.runtime, opts.Duration)
			if err != nil {
				return ToolInvokeResponse{}, err
			}
			input["change"] = true
			output = jsonString(result)
			capture.changeWait = &result
		} else if err := sleepWithContext(ctx, opts.Duration); err != nil {
			return ToolInvokeResponse{}, err
		}
		if err := ctx.Err(); err != nil {
			return ToolInvokeResponse{}, err
		}
		// Preserve wait 0 as a way to request a model-facing observation,
		// but leave all capture to the existing shell finalizer.
		capture.needsScreenshot = true
		capture.calls = append(capture.calls, deviceCLIToolEvidence{Tool: "device_cli_wait", Input: input})
		return ToolInvokeResponse{Output: output}, nil
	}
	calls, err := devicecli.Calls(args)
	if err != nil {
		err = devicecli.WithUsage(args, err)
		return ToolInvokeResponse{IsError: true, Error: err.Error(), ToolError: NewToolError(CodeInvalidArguments, err.Error())}, nil
	}
	scoped := context.WithValue(ctx, deviceCLICaptureKey{}, capture)
	if len(capture.calls)+deviceCLIActionCount(calls) > maxDeviceCLIActions {
		return ToolInvokeResponse{}, fmt.Errorf("device-cli action limit per shell reached; continue in a new shell call")
	}
	if args[0] == "look" {
		options, _ := devicecli.ParseLookOptions(args[1:]) // validated by Calls
		if capture.deferObservation && !options.Save {
			// Attach the screen to this shell result. A region adds a detail crop.
			capture.needsScreenshot = true
			input := map[string]any{}
			if options.Region != nil {
				region := *options.Region
				capture.zoom = &region
				input["region"] = []int{region.Min.X, region.Min.Y, region.Max.X, region.Max.Y}
			}
			// The frame is captured at shell exit; the evidence stays failed
			// unless finishShell captures it. Show the screen read now rather
			// than leaving the Live Activity on the generic shell step.
			if report, ok := ctx.Value(deviceCLIActivityKey{}).(func(RunEvent)); ok {
				report(RunEvent{Type: runEventToolCall, ToolName: "screenshot", Timestamp: time.Now()})
			}
			capture.lookEvidence = append(capture.lookEvidence, len(capture.calls))
			capture.calls = append(capture.calls, deviceCLIToolEvidence{Tool: "screenshot", Input: input, IsError: true})
			return ToolInvokeResponse{}, nil
		}
		// Return the raw screenshot only to the CLI process, which saves the file.
		return capture.invoke(scoped, s, calls[0])
	}
	if calls[0].AppData {
		// Data-only operations do not trigger a final capture. They may switch
		// to the companion app, so a remembered field no longer locates focus.
		capture.setFocus(nil)
		capture.focusTappedAt = time.Time{}
		return capture.invoke(scoped, s, calls[0])
	}
	if capture.deferObservation || typeAtFocus(calls[0]) != nil {
		// Standalone type --at shares the foreground tap, settle, and hint path.
		if typeAtFocus(calls[0]) != nil {
			// Negotiate before tapping, not inside the one-second focus window.
			defer beginStabilityCapture(ctx, s.runtime.toolSnapshot().ScreenProvider(), true)()
		}
		return capture.executeInShell(scoped, s, calls)
	}
	// Standalone HTTP drag retains its existing per-phase verification.
	drag := &compositeDrag{}
	scoped = context.WithValue(scoped, compositeDragKey{}, drag)
	defer drag.cleanup(scoped)
	var result ToolInvokeResponse
	for i, call := range calls {
		if err := scoped.Err(); err != nil {
			return result, err
		}
		result, err = capture.invoke(scoped, s, call)
		if err != nil || result.IsError {
			return result, err
		}
		if visual, ok := parseScreenshotObservation(result.Output); ok {
			result.Output = visual.Result.ActionOutput
			if i+1 < len(calls) && visual.Result.ScreenStable != nil && !*visual.Result.ScreenStable {
				const message = "screen did not stabilize after drag start; destination release not sent"
				result.IsError, result.Error = true, message
				result.ToolError = NewToolError(CodeStepExpectationUnmet, message)
				return result, nil
			}
		}
	}
	if err := scoped.Err(); err != nil {
		return result, err
	}
	drag.release = nil
	return result, nil
}

// typeAtFocus returns the field point of a type --at command.
func typeAtFocus(call devicecli.Call) map[string]int {
	if call.Tool != "enter_text" {
		return nil
	}
	at, _ := call.Input["focus"].(map[string]int)
	return at
}

// deviceCLIActionCount counts dispatched actions, including the tap of type --at.
func deviceCLIActionCount(calls []devicecli.Call) int {
	n := len(calls)
	for _, call := range calls {
		if typeAtFocus(call) != nil {
			n++
		}
	}
	return n
}

func (c *deviceCLICapture) executeInShell(ctx context.Context, s *Server, calls []devicecli.Call) (ToolInvokeResponse, error) {
	ctx = context.WithValue(ctx, compositeDragKey{}, &c.drag)
	var result ToolInvokeResponse
	for _, call := range calls {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		c.needsScreenshot = true
		callCtx := ctx
		if call.Tool == "enter_text" {
			tappedNow := false
			if at := typeAtFocus(call); at != nil {
				// Attach the iOS USB keyboard before tapping the field so iOS
				// does not open the software keyboard and re-enumerate USB
				// between focusing the field and typing into it.
				if tools := s.runtime.toolSnapshot(); tools != nil && tools.iosKeyboardIsolation != nil {
					if batch := tools.iosKeyboardIsolation.batchFromContext(ctx); batch != nil {
						if err := batch.beginGUI(ctx); err != nil {
							return ToolInvokeResponse{IsError: true, Error: err.Error()}, nil
						}
					}
				}
				// type --at: tap through the recorded CLI path, then type without
				// a second tap or the fixed focus delay of enter_text's focus input.
				tap := devicecli.Call{Tool: "touch_gesture", Input: map[string]any{"type": "tap", "point": at}}
				result, err := c.invoke(ctx, s, tap)
				c.trackFocus(tap, result, err)
				if err != nil || result.IsError {
					return result, err
				}
				input := make(map[string]any, len(call.Input))
				for key, value := range call.Input {
					if key != "focus" {
						input[key] = value
					}
				}
				call.Input = input
				tappedNow = true
			}
			if !c.focusTappedAt.IsZero() {
				c.settleForTyping(ctx, s)
			}
			if focus := c.currentFocus(); focus != nil {
				callCtx = context.WithValue(ctx, deviceCLIFocusHintKey{}, deviceCLIFocusHintValue{point: focus, tappedNow: tappedNow})
			}
		}
		var err error
		result, err = c.invoke(callCtx, s, call)
		c.trackFocus(call, result, err)
		if err != nil || result.IsError {
			return result, err
		}
		if call.Tool == "touch_gesture" && call.Input["type"] == "tap" {
			c.reportScreenWait(ctx)
			if err := sleepWithContext(ctx, devicecli.TapSettleDelay); err != nil {
				return result, err
			}
		}
		if call.Tool == "screenshot" {
			if visual, ok := parseScreenshotObservation(result.Output); ok {
				result.Output = screenshotObservationStatusSummary(call.Tool, visual.Result)
			}
		}
	}
	return result, ctx.Err()
}

// reportScreenWait shows the settle step after an action this shell sent. A
// wait before any action has nothing to settle, so the shell keeps its own
// result.
func (c *deviceCLICapture) reportScreenWait(ctx context.Context) {
	if !c.activityReported {
		return
	}
	if report, ok := ctx.Value(deviceCLIActivityKey{}).(func(RunEvent)); ok {
		report(RunEvent{Type: runEventToolProgress, ProgressKey: toolProgressWaitStableScreen})
	}
}

// Poll once per shell that sent UI input, even if a later command failed.
// Use the internal waiter: its public Call would also take a second screenshot.
func (c *deviceCLICapture) waitForFinalScreen(ctx context.Context, tools *ToolSet) waitStableScreenResult {
	// A trailing conditional wait already checked stability within its budget.
	if w := c.changeWait; w != nil {
		return waitStableScreenResult{OK: true, Stable: w.Stable, ElapsedMs: w.ElapsedMs}
	}
	if c.turnCheckPoint != nil {
		// Transient landscape direction reactions (such as video controls) can
		// fade before a moving screen settles, so use the short turn-check delay.
		c.reportScreenWait(ctx)
		_ = sleepWithContext(ctx, touchpadTurnPendingObserveDelay)
		return waitStableScreenResult{}
	}
	if !slices.ContainsFunc(c.calls, deviceCLIToolEvidence.dispatchedUIAction) {
		return waitStableScreenResult{}
	}
	tool, _ := tools.Get("wait_for_stable_screen")
	waiter, ok := tool.(stableScreenWaiter)
	if !ok {
		return waitStableScreenResult{}
	}
	c.reportScreenWait(ctx)
	result, err := waiter.wait(ctx, "{}")
	if err != nil {
		if ctx.Err() == nil {
			logging.Warnf("agent", "device_cli", "stability check failed; taking a best-effort screenshot: %v", err)
		}
		return waitStableScreenResult{}
	}
	return result
}

const (
	iosURLSchemeBackgroundConfirmTimeout = 1500 * time.Millisecond
	iosURLSchemeBackgroundConfirmPoll    = 50 * time.Millisecond
)

func directBridgeOpenAppInfo(output string) (target, mechanism string) {
	var out struct {
		Method    string `json:"method"`
		Target    string `json:"target"`
		Mechanism string `json:"mechanism"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(output)), &out) != nil || out.Method != "open_app" {
		return "", ""
	}
	return strings.TrimSpace(out.Target), strings.TrimSpace(out.Mechanism)
}

func directBridgeOpenAppTarget(output string) string {
	target, _ := directBridgeOpenAppInfo(output)
	return target
}

// iOS UIApplication.open returns success immediately even when the OS shows a
// first-time `"Aico App" wants to open "<App>"` confirmation alert. When the
// switch succeeds, the companion app moves to background (or disconnects);
// when blocked by the alert it stays inactive/active.
func waitIOSURLSchemeBackgrounded(ctx context.Context, pb *PhoneBridge, timeout time.Duration) bool {
	if pb == nil {
		return true
	}
	backgrounded := func() bool {
		status := pb.getStatus()
		if !status.Connected {
			return true
		}
		return strings.EqualFold(strings.TrimSpace(status.AppState), "background")
	}
	if backgrounded() {
		return true
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(iosURLSchemeBackgroundConfirmPoll)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return backgrounded()
		case <-ticker.C:
			if backgrounded() {
				return true
			}
		}
	}
}

// confirmedOpenAppTarget identifies an open_app call whose launch is already
// confirmed without another screenshot/VLM pass: either a direct Phone Bridge
// launch or a system-search launch whose internal VLM confirmed the app opened
// with no blocking popup over it. Note that devicecli.WriteResult strips
// "ok": true from successful CLI JSON output, so omitted ok is valid when
// no error is present.
func confirmedOpenAppTarget(output string) string {
	if target := directBridgeOpenAppTarget(output); target != "" {
		return target
	}
	var out struct {
		OK     *bool    `json:"ok"`
		Error  string   `json:"error"`
		Target string   `json:"target"`
		Steps  []string `json:"steps"`
		Popup  any      `json:"popup"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(output)), &out) != nil {
		return ""
	}
	if (out.OK != nil && !*out.OK) || strings.TrimSpace(out.Error) != "" || out.Popup != nil {
		return ""
	}
	if !slices.Contains(out.Steps, "app open confirmed") {
		return ""
	}
	return strings.TrimSpace(out.Target)
}

func isDeterministicNavOrSwipeCall(call deviceCLIToolEvidence) bool {
	switch call.Tool {
	case "quick_action":
		action, _ := call.Input["action"].(string)
		switch action {
		case "back", "home", "app_switch", "notification_center", "control_center":
			return true
		}
	case "touch_gesture":
		kind, _ := call.Input["type"].(string)
		return kind == "swipe"
	}
	return false
}

// Finalize only after the shell and all in-flight CLI requests have stopped.
// Use the parent tool context so a shell deadline can still show partial effects.
func (c *deviceCLICapture) finishShell(ctx context.Context, r *Runtime, succeeded bool) error {
	if c.focusChanged {
		r.deviceCLIFocus.store(c.focus, c.focusAt)
	}
	defer c.drag.cleanup(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.needsScreenshot {
		return nil
	}
	if !succeeded && c.drag.release != nil {
		c.drag.cleanup(ctx)
		c.drag.release = nil
	}
	deterministic := succeeded && ctx.Value(deterministicStepKey{}) == true &&
		len(c.calls) == 1 && !c.calls[0].IsError && !c.calls[0].NotDispatched
	tools := r.toolSnapshot()
	// Confirmed single-step app launches (direct Phone Bridge URL-scheme opens
	// whose companion app actually moved to background, or search_launch_app
	// with internal VLM confirmation and no popup) do not need a post-action
	// screenshot or a cold HDMI stability warm-up.
	if deterministic && c.calls[0].Tool == "open_app" && confirmedOpenAppTarget(c.directOutput) != "" {
		_, mechanism := directBridgeOpenAppInfo(c.directOutput)
		confirmed := true
		if mechanism == "ios_url_scheme" && tools != nil && tools.phoneBridge != nil {
			waitStart := time.Now()
			confirmed = waitIOSURLSchemeBackgrounded(ctx, tools.phoneBridge, iosURLSchemeBackgroundConfirmTimeout)
			if !confirmed {
				c.launchUnconfirmed = true
				logging.Infof("agent", "device_cli", "open_app ios_url_scheme did not background within %dms; taking verification screenshot", time.Since(waitStart).Milliseconds())
			}
		}
		if confirmed {
			r.waitReference.Store(nil)
			logging.Infof("agent", "device_cli", "observation_timing: wait_ms=0 screenshot_ms=0 prepare_ms=0 grounding_ms=0 compress_ms=0 total_ms=0 skipped=deterministic")
			c.drag.release = nil
			return nil
		}
	}
	if c.turnCheckPoint == nil && c.changeWait == nil && slices.ContainsFunc(c.calls, deviceCLIToolEvidence.dispatchedUIAction) {
		defer beginStabilityCapture(ctx, tools.ScreenProvider(), true)()
	}
	start := time.Now()
	settled := c.waitForFinalScreen(ctx, tools)
	waited := time.Now()
	if err := ctx.Err(); err != nil {
		return err
	}
	if deterministic {
		gestureMoved := isDeterministicNavOrSwipeCall(c.calls[0]) && settled.OK && settled.Stable &&
			settled.IgnoredMotionBlocks == 0 && settled.FramesDiffered != nil && *settled.FramesDiffered
		if gestureMoved {
			c.frame.Result.ScreenStable = &settled.Stable
			c.frame.Result.StableWaitMs = &settled.ElapsedMs
			if settled.FramesDiffered != nil && settled.IgnoredMotionBlocks == 0 {
				c.frame.Result.FramesDiffered = settled.FramesDiffered
			}
			r.waitReference.Store(nil)
			logging.Infof("agent", "device_cli", "observation_timing: wait_ms=%d screenshot_ms=0 prepare_ms=0 grounding_ms=0 compress_ms=0 total_ms=%d skipped=deterministic",
				waited.Sub(start).Milliseconds(), time.Since(start).Milliseconds())
			c.drag.release = nil
			return nil
		}
	}
	// The inline request returns the plain JPEG and optional annotation
	// together. Bound the annotation, not the tool delivering the original:
	// otherwise a late successful response is discarded by tool execution.
	ground := c.turnCheckPoint == nil && tools.UIGroundingEnabled()
	// When a deterministic gesture already settled without frames_differed
	// (e.g. a fast swipe that finished before polling started), capture a plain
	// frame first so progress_compare can verify movement without paying NPU
	// grounding latency; fall back to grounding only if the screen did not move.
	deferInlineGround := deterministic && isDeterministicNavOrSwipeCall(c.calls[0]) &&
		settled.OK && settled.Stable && settled.IgnoredMotionBlocks == 0 && c.progress.started
	groundDeadline := waited.Add(5 * time.Second)
	if ground && !deferInlineGround {
		ctx = context.WithValue(ctx, deferredGroundingKey{}, &deferredGrounding{})
	}
	shotCtx := withProgressSample(context.WithValue(ctx, deviceCLICaptureKey{}, c), &c.progress.final, c.progress.tap)
	if !ground || deferInlineGround {
		var cancel context.CancelFunc
		shotCtx, cancel = context.WithDeadline(shotCtx, groundDeadline)
		defer cancel()
	}
	s := &Server{runtime: r, logger: r.logger}
	if c.activityReported {
		shotCtx = withToolProgressReporter(shotCtx, func(ToolProgress) {})
		if c.activitySucceeded {
			report := ctx.Value(deviceCLIActivityKey{}).(func(RunEvent))
			report(RunEvent{Type: runEventToolProgress, ProgressKey: toolProgressReadScreen})
		}
	}
	result, err := invokeDeviceHTTP(shotCtx, s, devicecli.Call{Tool: "screenshot", Input: map[string]any{}})
	captured := time.Now()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err == nil && !result.IsError {
		c.frame, _ = parseScreenshotObservation(result.Output)
	}
	if len(c.frame.ImageBytes) == 0 {
		r.waitReference.Store(nil)
		return fmt.Errorf("final screenshot unavailable; inspect the screen before retrying any action")
	}
	if settled.OK {
		c.frame.Result.ScreenStable = &settled.Stable
		c.frame.Result.StableWaitMs = &settled.ElapsedMs
		if settled.FramesDiffered != nil && settled.IgnoredMotionBlocks == 0 {
			c.frame.Result.FramesDiffered = settled.FramesDiffered
		}
	}
	for _, i := range c.lookEvidence {
		c.calls[i].IsError = false
	}
	if c.zoom != nil {
		// Crop the full-resolution capture before the model frame is downscaled.
		c.zoomFrame = cropCLIZoom(c.frame, *c.zoom)
	}
	// Grounding replaces ImageBytes. Preserve the original JPEG without copying it.
	c.progress.finalJPEG = c.frame.ImageBytes
	// A contact can outlive this shell's cleanup callback. Local providers
	// also know when a failed gesture succeeded in releasing the contact.
	if provider, ok := tools.MNKProvider().(interface{ DragActive() bool }); ok {
		c.progress.dragHeld = provider.DragActive()
	} else if touch, _ := tools.Get("touch_gesture"); touch != nil {
		if action, ok := touch.(*postActionScreenshotTool); ok && action.dragHeld != nil {
			c.progress.dragHeld = action.dragHeld.Load()
		}
	}
	if deferInlineGround {
		if ratio, feedback, ok := c.progress.compare(nil); ok && (ratio > 0 || feedback > tapFeedbackLumaThreshold) {
			ground = false
		}
	}
	// Ground only the final model-facing frame.
	// Keep the original capture if the detector is absent or fails.
	prepared := time.Now()
	if ground && c.frame.Result.Grounding == nil {
		tool, _ := tools.Get("screenshot")
		if grounder, ok := tool.(screenshotResultGrounder); ok {
			result := &c.frame.Result.screenshotResult
			groundCtx, cancel := context.WithDeadline(ctx, groundDeadline)
			if groundCtx.Err() == nil {
				grounder.groundResult(groundCtx, result)
			} else {
				result.Grounding = newScreenshotGrounding(nil, groundCtx.Err())
			}
			cancel()
			if result.Grounding != nil && result.Grounding.Error == "" {
				if marked, err := base64.StdEncoding.DecodeString(result.Data); err == nil && len(marked) > 0 {
					c.frame.ImageBytes = marked
				}
			}
		}
	}
	grounded := time.Now()
	if point := c.turnCheckPoint; point != nil && (point.X != 500 || point.Y != 500) {
		markers := []touchGesturePostMarkerInfo{
			*point,
			{Type: touchMarkerMirror, X: 1000 - point.X, Y: 1000 - point.Y},
		}
		if marked, err := drawTouchGesturePostMarkers(c.frame.ImageBytes, markers); err == nil && len(marked) > 0 {
			c.frame.ImageBytes = marked
			c.frame.Result.Size = len(marked)
		}
	}
	c.frame = compressCLIFrame(c.frame)
	logging.Infof("agent", "device_cli", "observation_timing: wait_ms=%d screenshot_ms=%d prepare_ms=%d grounding_ms=%d compress_ms=%d total_ms=%d",
		waited.Sub(start).Milliseconds(), captured.Sub(waited).Milliseconds(), prepared.Sub(captured).Milliseconds(),
		grounded.Sub(prepared).Milliseconds(), time.Since(grounded).Milliseconds(), time.Since(start).Milliseconds())
	c.frame.Result.Data = ""
	if err := ctx.Err(); err != nil {
		return err
	}
	r.rememberWaitReference(tools, c.progress.final, c.progress.finalJPEG)
	c.drag.release = nil // a successful split start hands off to a later shell
	return nil
}

// Record the controller outcome, not what the shell text requested. Internal
// fallback screenshots and cleanup calls do not count as user-facing actions.
func (c *deviceCLICapture) invoke(ctx context.Context, s *Server, call devicecli.Call) (ToolInvokeResponse, error) {
	report, _ := ctx.Value(deviceCLIActivityKey{}).(func(RunEvent))
	if report != nil {
		c.activityReported = true
		report(RunEvent{Type: runEventToolCall, ToolName: call.Tool, ToolInput: deviceCLIActivityInput(call), Timestamp: time.Now()})
		ctx = withToolProgressReporter(ctx, func(progress ToolProgress) {
			report(RunEvent{Type: runEventToolProgress, ToolName: call.Tool, ProgressKey: progress.Key})
		})
	}
	// A new turn check records its point in TouchGestureTool.Call. Keep the
	// previous point only if we know no new input was sent.
	previousPoint := c.turnCheckPoint
	if call.Tool != "screenshot" {
		c.turnCheckPoint = nil
	}
	result, err := invokeDeviceHTTP(ctx, s, call)
	completed := result.ToolError != nil && result.ToolError.Details[postActionCompletedDetail] == true
	skipped := actionNotDispatched(result.ToolError)
	evidence := deviceCLIToolEvidence{
		Tool: call.Tool, Input: call.Input, NotDispatched: skipped,
		IsError: err != nil || skipped || (result.IsError && !completed),
	}
	if err == nil {
		evidence.DurationMs = &result.DurationMs
	}
	// An already confirmed turn makes a probe a successful no-op.
	if call.Tool == "touch_gesture" && call.Input["type"] == touchpadOrientationProbeType && !evidence.IsError {
		var probe struct {
			Probed bool `json:"probed"`
		}
		if json.Unmarshal([]byte(result.Output), &probe) == nil {
			evidence.NotDispatched = !probe.Probed
		}
	}
	if err == nil && evidence.NotDispatched {
		c.turnCheckPoint = previousPoint
	}
	if result.ToolError != nil {
		evidence.ErrorCode = result.ToolError.Code
	}
	c.calls = append(c.calls, evidence)
	if report != nil {
		c.activitySucceeded = !evidence.IsError
		event := RunEvent{Type: "tool_result", ToolName: call.Tool, IsError: evidence.IsError}
		if event.IsError && result.ToolError != nil &&
			(liveActivityToolRequiresApp(call.Tool) || (call.Tool == "enter_text" && call.Input["route"] == "app")) {
			switch result.ToolError.Code {
			case CodeBridgeNotConnected, CodeAppBackgrounded:
				event.ToolStatus = LiveActivityStageWaitingApp
			}
		}
		report(event)
	}
	return result, err
}

// Keep only operation names used by Live Activity's localized labels.
func deviceCLIActivityInput(call devicecli.Call) string {
	if call.Tool == "touch_gesture" {
		kind, _ := call.Input["type"].(string)
		switch kind {
		case "tap", "tap_sequence", "long_press", "swipe":
			return jsonString(map[string]any{"type": kind})
		}
	}
	if input := deviceCLIOperationInput(call.Tool, call.Input); len(input) != 0 {
		return jsonString(input)
	}
	return ""
}

func deviceCLIOperationInput(tool string, input map[string]any) map[string]any {
	switch tool {
	case toolBridgeClipboard, toolBridgeCalendar, toolBridgeContacts, toolBridgeNotification,
		toolBridgeLocation, toolBridgeHealth:
		action, _ := input["action"].(string)
		switch action {
		case "read", "write", "query", "create", "update", "delete", "send", "get":
			return map[string]any{"action": action}
		}
	}
	return map[string]any{}
}

// App data also inherits the per-command BLE Wake and return-entry routes
// previously available through direct Bridge tools. App typing keeps its own gate.
func phoneBridgeCanAttemptAppData(ctx context.Context, bridge *PhoneBridge, call devicecli.Call) bool {
	if bridge == nil {
		return false
	}
	if phoneBridgeCanAttemptAppCLI(bridge) {
		return true
	}
	verb, _ := call.Input["action"].(string)
	command := strings.TrimPrefix(call.Tool, "bridge_") + "_" + verb
	status := bridge.getStatus()
	return phoneBridgeCanRestoreFromReturnEntry(status) ||
		(phoneBridgeCanUseBLEBackground(status, command) && bridge.bleWakeAvailable(ctx))
}

func invokeDeviceHTTP(ctx context.Context, s *Server, call devicecli.Call) (ToolInvokeResponse, error) {
	if call.AppData {
		tools := s.runtime.toolSnapshot()
		if tools == nil || !phoneBridgeCanAttemptAppData(ctx, tools.phoneBridge, call) {
			te := NewToolErrorWithDetails(CodeBridgeNotConnected, "No companion app route is available for this operation.", map[string]any{actionDispatchedDetail: false})
			return ToolInvokeResponse{IsError: true, Error: te.Message, ToolError: te}, nil
		}
	}
	body, err := json.Marshal(map[string]any{"input": call.Input})
	if err != nil {
		return ToolInvokeResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/api/tools/"+call.Tool, bytes.NewReader(body))
	if err != nil {
		return ToolInvokeResponse{}, err
	}
	out := httptest.NewRecorder()
	s.handleToolInvoke(out, req)
	if out.Code != http.StatusOK {
		return ToolInvokeResponse{}, fmt.Errorf("%s: %s", call.Tool, strings.TrimSpace(out.Body.String()))
	}
	var result ToolInvokeResponse
	err = json.NewDecoder(io.LimitReader(out.Body, 24<<20)).Decode(&result)
	return result, err
}

// deviceCLIZoom is a detail crop requested with look --region.
type deviceCLIZoom struct {
	Region     image.Rectangle // normalized 0–1000 within the final frame
	ImageBytes []byte
	MIMEType   string
}

const maxCLIZoomHeight = 1080

func cropCLIZoom(v visualScreenshotObservation, region image.Rectangle) deviceCLIZoom {
	src, _, err := image.Decode(bytes.NewReader(v.ImageBytes))
	if err != nil {
		return deviceCLIZoom{}
	}
	b := src.Bounds()
	rect := image.Rect(
		b.Min.X+region.Min.X*b.Dx()/1000, b.Min.Y+region.Min.Y*b.Dy()/1000,
		b.Min.X+region.Max.X*b.Dx()/1000, b.Min.Y+region.Max.Y*b.Dy()/1000,
	).Intersect(b)
	if rect.Empty() {
		return deviceCLIZoom{}
	}
	w, h := rect.Dx(), rect.Dy()
	if h > maxCLIZoomHeight {
		w, h = max(1, w*maxCLIZoomHeight/h), maxCLIZoomHeight
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(rect.Min.X+x*rect.Dx()/w, rect.Min.Y+y*rect.Dy()/h))
		}
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}) != nil {
		return deviceCLIZoom{}
	}
	return deviceCLIZoom{Region: region, ImageBytes: out.Bytes(), MIMEType: "image/jpeg"}
}

func compressCLIFrame(v visualScreenshotObservation) visualScreenshotObservation {
	// Strip the duplicate base64 copy before retaining the frame.
	v.Result.Data = ""
	if v.Result.Height <= 1080 {
		return v
	}
	src, _, err := image.Decode(bytes.NewReader(v.ImageBytes))
	if err != nil {
		return v
	}
	b := src.Bounds()
	if b.Empty() {
		return v
	}
	w := max(1, b.Dx()*1080/b.Dy())
	dst := image.NewRGBA(image.Rect(0, 0, w, 1080))
	for y := 0; y < 1080; y++ {
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/1080))
		}
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, dst, &jpeg.Options{Quality: screenshotJPEGQuality}) != nil {
		return v
	}
	v.ImageBytes = out.Bytes()
	v.MIMEType = "image/jpeg"
	v.Result.Width = w
	v.Result.Height = 1080
	v.Result.Size = out.Len()
	return v
}

func deviceCLIStateMessages(frame visualScreenshotObservation, zoom deviceCLIZoom) []llms.MessageContent {
	if len(frame.ImageBytes) == 0 {
		return nil
	}
	caption := "Device CLI screenshot. Normalize coordinates within this image."
	if changed := frame.Result.ScreenChanged; changed != nil {
		caption += fmt.Sprintf(" screen_changed=%t.", *changed)
	}
	if stable := frame.Result.ScreenStable; stable != nil && !*stable {
		caption += " The stability check timed out. The screen may still be moving; inspect the image before acting."
	}
	if grounding := screenshotGroundingCaption(frame.Result.Grounding, "normalized device-cli coordinates (0–1000)"); grounding != "" {
		caption += "\n" + grounding
	}
	parts := []llms.ContentPart{llms.TextPart(caption), buildImagePart(frame.MIMEType, frame.ImageBytes)}
	if len(zoom.ImageBytes) > 0 {
		r := zoom.Region
		parts = append(parts,
			llms.TextPart(fmt.Sprintf("Detail crop of region (%d,%d)-(%d,%d) of the screenshot above, for reading only. Take tap coordinates from the full screenshot.", r.Min.X, r.Min.Y, r.Max.X, r.Max.Y)),
			buildImagePart(zoom.MIMEType, zoom.ImageBytes))
	}
	return []llms.MessageContent{{Role: llms.ChatMessageTypeHuman, Parts: parts}}
}
