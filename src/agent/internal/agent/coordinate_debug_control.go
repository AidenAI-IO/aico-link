package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"mime"
	"net/http"

	"aico-agent/internal/agent/mnk"
)

type coordinateControlRequest struct {
	FrameSeq string                `json:"frame_seq"`
	Mapping  mnk.CoordinateMapping `json:"mapping"`
	Gesture  mnk.MNKRequest        `json:"gesture"`
}

// Validate presence on the wire before numeric MNK fields default to zero.
func validCoordinateGestureCoordinates(raw json.RawMessage, operation string) bool {
	var wire struct {
		Click       *struct{ X, Y *float64 } `json:"click"`
		DoubleClick *struct{ X, Y *float64 } `json:"double_click"`
		Swipe       *struct {
			Path [][]*float64 `json:"path"`
		} `json:"swipe"`
	}
	if json.Unmarshal(raw, &wire) != nil {
		return false
	}
	switch operation {
	case "click":
		return wire.Click != nil && wire.Click.X != nil && wire.Click.Y != nil
	case "double_click":
		return wire.DoubleClick != nil && wire.DoubleClick.X != nil && wire.DoubleClick.Y != nil
	case "swipe":
		if wire.Swipe == nil {
			return false
		}
		for _, point := range wire.Swipe.Path {
			if len(point) != 2 || point[0] == nil || point[1] == nil {
				return false
			}
		}
	}
	return true // Unsupported operations are rejected by the request validator.
}

func videoControlTouchpad(provider mnk.Provider) (mnk.TouchpadTurnProvider, bool) {
	p, ok := provider.(interface {
		mnk.TouchpadTurnProvider
		IsTouchpad() bool
	})
	if !ok || !p.IsTouchpad() {
		return nil, false
	}
	return p, true
}

// Remote gestures deliberately omit post-action screenshots and stable-screen
// waits: the open video subscription supplies the visual acknowledgement.
func (s *Server) handleCoordinateDebugControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeCoordinateDebugTapError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		writeCoordinateDebugTapError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var req coordinateControlRequest
	wire := struct {
		*coordinateControlRequest
		Gesture json.RawMessage `json:"gesture"`
	}{coordinateControlRequest: &req}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "invalid control request")
		return
	}
	gestureDecoder := json.NewDecoder(bytes.NewReader(wire.Gesture))
	gestureDecoder.DisallowUnknownFields()
	if err := decoder.Decode(&struct{}{}); err != io.EOF || gestureDecoder.Decode(&req.Gesture) != nil ||
		!validCoordinateGestureCoordinates(wire.Gesture, req.Gesture.Operation) || !validCoordinateControlRequest(req) {
		writeCoordinateDebugTapError(w, http.StatusBadRequest, "invalid gesture or frame mapping")
		return
	}
	provider := mnkProviderFromRuntime(s.runtime)
	if provider == nil {
		writeCoordinateDebugTapError(w, http.StatusServiceUnavailable, "mnk provider not configured")
		return
	}
	if touchpad, ok := videoControlTouchpad(provider); ok {
		if req.Mapping.TouchpadTurn == nil || *req.Mapping.TouchpadTurn != touchpad.TouchpadTurn() {
			writeCoordinateDebugTapError(w, http.StatusConflict, "Touchpad direction changed; wait for a new video frame")
			return
		}
	}
	release, _, _ := s.runtime.devicePermission.tryAcquire("")
	if release == nil {
		writeCoordinateDebugTapError(w, http.StatusConflict, "device input is busy")
		return
	}
	defer release()
	ctx := mnk.WithCoordinateMapping(r.Context(), req.Mapping)
	body, _ := json.Marshal(req.Gesture)
	request := r.Clone(ctx)
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	w.Header().Set("X-Control-Frame-Seq", req.FrameSeq)
	mnk.NewHTTPHandler(provider).ServeHTTP(w, request)
}

func validCoordinateControlRequest(req coordinateControlRequest) bool {
	m := req.Mapping
	a := m.Active
	if req.FrameSeq == "" || len(req.FrameSeq) > 20 || m.Width < 2 || m.Width > 8192 || m.Height < 2 || m.Height > 8192 ||
		!a.Valid || a.X < 0 || a.Y < 0 || a.Width < 2 || a.Height < 2 || a.Width > m.Width || a.Height > m.Height ||
		a.X > m.Width-a.Width || a.Y > m.Height-a.Height {
		return false
	}
	for _, digit := range req.FrameSeq {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	pointOK := func(x, y float64) bool {
		return !math.IsNaN(x) && !math.IsInf(x, 0) && !math.IsNaN(y) && !math.IsInf(y, 0) && x >= 0 && x <= 1000 && y >= 0 && y <= 1000
	}
	g := req.Gesture
	switch g.Operation {
	case "click":
		if g.Click == nil || !pointOK(g.Click.X, g.Click.Y) || g.Click.HoldMs < 0 || g.Click.HoldMs > 2000 {
			return false
		}
		g.Click.Button = mnk.ButtonLeft
		return true
	case "double_click":
		if g.DoubleClick == nil || !pointOK(g.DoubleClick.X, g.DoubleClick.Y) {
			return false
		}
		g.DoubleClick.Button = mnk.ButtonLeft
		return true
	case "swipe":
		p := g.Swipe
		if p == nil || len(p.Path) < 2 || len(p.Path) > 64 || p.DurationMs < 1 || p.DurationMs > 5000 ||
			p.HoldBeforeMs < 0 || p.HoldBeforeMs > 2000 || p.HoldAfterMs < 0 || p.HoldAfterMs > 1000 || p.Steps < 0 || p.Steps > 100 {
			return false
		}
		p.Button = mnk.ButtonLeft
		for _, point := range p.Path {
			if !pointOK(point[0], point[1]) {
				return false
			}
		}
		return true
	}
	return false
}
