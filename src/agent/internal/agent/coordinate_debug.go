package agent

import (
	"aico-agent/internal/agent/screen"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// handleDebug serves the device diagnostics workspace.
func (s *Server) handleDebug(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if s.link().active() {
		s.serveIOSPage(w, false)
		return
	}
	if s.wdaControl() != nil {
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, strings.Replace(debugHTML, `data-page="debug"`, `data-page="debug" data-wda="true"`, 1))
		return
	}
	w.Write([]byte(debugHTML))
}

// handleCoordinateDebugRedirect keeps existing preview bookmarks usable.
func (s *Server) handleCoordinateDebugRedirect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	http.Redirect(w, r, "/debug#coordinate", http.StatusTemporaryRedirect)
}

type coordinateDebugTapRequest struct {
	coordinateDebugScreenshotOptions
	X    int    `json:"x"`
	Y    int    `json:"y"`
	Type string `json:"type"`
}

type coordinateDebugTapResponse struct {
	OK         bool                                       `json:"ok"`
	Error      string                                     `json:"error,omitempty"`
	ActionType string                                     `json:"action_type,omitempty"`
	Screenshot *coordinateDebugPostActionScreenshotResult `json:"screenshot,omitempty"`
}

type coordinateDebugPostActionScreenshotResult struct {
	coordinateDebugScreenshotResult
	ActionOutput  string   `json:"action_output,omitempty"`
	ScreenStable  *bool    `json:"screen_stable,omitempty"`
	StableWaitMs  *int64   `json:"stable_wait_ms,omitempty"`
	ScreenChanged *bool    `json:"screen_changed,omitempty"`
	LastDiff      *float64 `json:"last_diff,omitempty"`
}

func writeCoordinateDebugTapError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(coordinateDebugTapResponse{
		OK:    false,
		Error: message,
	})
}

func (s *Server) readCoordinateDebugRequest(w http.ResponseWriter, r *http.Request, req interface{ validConfidence() bool }) bool {
	if r.Method != http.MethodPost {
		writeCoordinateDebugTapError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return false
	}
	if s.runtime == nil || s.runtime.toolSnapshot() == nil {
		writeCoordinateDebugTapError(w, http.StatusServiceUnavailable, "runtime not configured")
		return false
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		writeCoordinateDebugTapError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(req); err != nil {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "invalid JSON request")
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "invalid JSON request")
		return false
	}
	if !req.validConfidence() {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "confidence must be in range 0–1")
		return false
	}
	return true
}

func (s *Server) handleCoordinateDebugScreenshot(w http.ResponseWriter, r *http.Request) {
	options := coordinateDebugScreenshotOptions{CropBlackBars: true}
	if !s.readCoordinateDebugRequest(w, r, &options) {
		return
	}
	result, err := s.captureCoordinateDebugScreenshot(r.Context(), options)
	if err != nil {
		writeCoordinateDebugTapError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(result)
}

func (s *Server) handleCoordinateDebugTap(w http.ResponseWriter, r *http.Request) {
	var req coordinateDebugTapRequest
	req.CropBlackBars = true
	if !s.readCoordinateDebugRequest(w, r, &req) {
		return
	}
	if req.X < 0 || req.X > 1000 || req.Y < 0 || req.Y > 1000 {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "x and y must be in range 0-1000")
		return
	}

	gestureType := req.Type
	switch gestureType {
	case "", "tap":
		gestureType = "tap"
	case "double_tap", "long_press":
	default:
		http.Error(w, `{"ok":false,"error":"unsupported tap type"}`, http.StatusBadRequest)
		return
	}

	tool, ok := s.runtime.toolSnapshot().Get("touch_gesture")
	if !ok {
		http.Error(w, `{"ok":false,"error":"touch_gesture tool unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	release, _, _ := s.runtime.devicePermission.tryAcquire("")
	if release == nil {
		writeCoordinateDebugTapError(w, http.StatusConflict, "device input is busy")
		return
	}
	defer release()
	currentScreen := s.coordinateDebugScreen()
	mappingState := screen.ScreenMappingState{}
	if currentScreen != nil {
		mappingState = currentScreen.MappingState()
		defer currentScreen.RestoreMappingState(mappingState)
	}

	// The debug page sends where it is told. On a landscape iPhone touchpad
	// mirror_ok uses the current turn, the default one until confirmed,
	// instead of refusing; a touch that reacts at the mirror shows the
	// operator to adjust x and y.
	toolInput, err := json.Marshal(map[string]any{
		"type": gestureType,
		"point": map[string]int{
			"x": req.X,
			"y": req.Y,
		},
		"mirror_ok": true,
	})
	if err != nil {
		http.Error(w, `{"ok":false,"error":"failed to encode tap payload"}`, http.StatusInternalServerError)
		return
	}

	// Override the live setting only for this action, before touch markers
	// are drawn. An uncropped preview needs its own full-frame capture below.
	if action, ok := tool.(*postActionScreenshotTool); ok {
		local := *action
		local.SetUIGroundingFunc(func() bool {
			return req.Grounding && req.CropBlackBars && mappingState.Width > 0 && mappingState.Height > 0
		})
		tool = &local
	}
	toolCtx, _ := WithToolError(req.groundingContext(r.Context()))
	output, err := tool.Call(toolCtx, string(toolInput))
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"ok":false,"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	if te := ToolErrorFromContext(toolCtx); te != nil {
		http.Error(w, fmt.Sprintf(`{"ok":false,"error":%q}`, te.Message), httpStatusForToolError(te))
		return
	}
	if currentScreen != nil {
		currentScreen.RestoreMappingState(mappingState)
	}

	var actionResult postActionScreenshotResult
	if err := json.Unmarshal([]byte(output), &actionResult); err != nil {
		http.Error(w, fmt.Sprintf(`{"ok":false,"error":"invalid tool output: %s"}`, err), http.StatusInternalServerError)
		return
	}
	var screenshotPayload coordinateDebugPostActionScreenshotResult
	if req.CropBlackBars && actionResult.Data != "" && actionResult.Format != "" &&
		coordinateDebugScreenshotMatchesMapping(actionResult.screenshotResult, mappingState) {
		screenshotPayload = coordinateDebugPostActionScreenshotResult{
			coordinateDebugScreenshotResult: *s.coordinateDebugScreenshotResultFromScreenState(actionResult.screenshotResult),
			ActionOutput:                    actionResult.ActionOutput,
			ScreenStable:                    actionResult.ScreenStable,
			StableWaitMs:                    actionResult.StableWaitMs,
			LastDiff:                        actionResult.LastDiff,
		}
		screenshotPayload.Confidence = req.previewConfidence()
	} else {
		screenshotResult, err := s.captureCoordinateDebugScreenshot(r.Context(), req.coordinateDebugScreenshotOptions)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"ok":false,"error":"post-action screenshot failed: %s"}`, err), http.StatusInternalServerError)
			return
		}
		// A direction check marks its point and mirror; carry the rings onto
		// the uncropped capture through its active area.
		if markers := coordinateDebugTurnMarkers(req, actionResult.ActionOutput); len(markers) > 0 {
			markCoordinateDebugScreenshot(screenshotResult, markers)
		}
		screenshotPayload = coordinateDebugPostActionScreenshotResult{
			coordinateDebugScreenshotResult: *screenshotResult,
			ActionOutput:                    actionResult.ActionOutput,
			ScreenStable:                    actionResult.ScreenStable,
			StableWaitMs:                    actionResult.StableWaitMs,
			LastDiff:                        actionResult.LastDiff,
		}
	}

	// Automatic post-action marking silently skips unsupported devices and
	// direction checks. An explicit preview should explain a plain image.
	if req.Grounding && screenshotPayload.Grounding == nil {
		screenshotPayload.Grounding = newScreenshotGrounding(nil, fmt.Errorf("grounding unavailable for this action"))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(coordinateDebugTapResponse{
		OK:         true,
		ActionType: gestureType,
		Screenshot: &screenshotPayload,
	})
}

func httpStatusForToolError(te *ToolError) int {
	if te == nil {
		return http.StatusInternalServerError
	}
	switch te.Category {
	case CategoryInvalidInput, CategoryUnsupported:
		return http.StatusBadRequest
	case CategoryPreconditionFailed, CategoryUserActionRequired, CategoryTransient:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// coordinateDebugTurnMarkers returns the rings of a landscape direction
// check, recognised by its action output, in active-area coordinates.
func coordinateDebugTurnMarkers(req coordinateDebugTapRequest, actionOutput string) []touchGesturePostMarkerInfo {
	if actionOutput != touchpadTurnPendingNote {
		return nil
	}
	x, y := float64(req.X), float64(req.Y)
	return []touchGesturePostMarkerInfo{{Type: "tap", X: x, Y: y}, {Type: touchMarkerMirror, X: 1000 - x, Y: 1000 - y}}
}

// markCoordinateDebugScreenshot draws markers given in active-area
// coordinates onto an uncropped capture.
func markCoordinateDebugScreenshot(result *coordinateDebugScreenshotResult, markers []touchGesturePostMarkerInfo) {
	active := result.SourceActiveArea
	if active == nil || !active.Valid || result.Width <= 1 || result.Height <= 1 {
		return
	}
	scaleX := float64(result.Width) / float64(max(result.SourceWidth, 1))
	scaleY := float64(result.Height) / float64(max(result.SourceHeight, 1))
	frameMarkers := make([]touchGesturePostMarkerInfo, 0, len(markers))
	for _, marker := range markers {
		px := (float64(active.X) + marker.X/1000*float64(active.Width-1)) * scaleX
		py := (float64(active.Y) + marker.Y/1000*float64(active.Height-1)) * scaleY
		marker.X = px / float64(result.Width-1) * 1000
		marker.Y = py / float64(result.Height-1) * 1000
		frameMarkers = append(frameMarkers, marker)
	}
	applyTouchGesturePostMarkers(&result.screenshotResult, frameMarkers)
}
