package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"time"

	"aico-agent/internal/agent/mnk"
	"nhooyr.io/websocket"
)

type previewTouchEvent struct {
	iosFrameRef
	Type   string `json:"type"`
	Points []struct {
		X *int `json:"x"`
		Y *int `json:"y"`
	} `json:"points"`
}

func (e previewTouchEvent) contacts(single bool) (pair [2]mnk.Point, ok bool) {
	if !e.validFrame() {
		return pair, false
	}
	if single {
		if len(e.Points) != 1 || (e.Source != "adb" && e.Source != "projection") {
			return pair, false
		}
	} else if len(e.Points) != 2 {
		return pair, false
	}
	for i, point := range e.Points {
		if point.X == nil || point.Y == nil || *point.X < 0 || *point.Y < 0 || *point.X > 1000 || *point.Y > 1000 {
			return pair, false
		}
		pair[i] = mnk.Point{X: float64(*point.X), Y: float64(*point.Y)}
	}
	return pair, single || pair[0] != pair[1]
}

func (s *Server) handleAndroidPointer(w http.ResponseWriter, r *http.Request) {
	s.servePreviewTouch(w, r, true)
}

func (s *Server) handleIOSPinch(w http.ResponseWriter, r *http.Request) {
	s.servePreviewTouch(w, r, false)
}

// A close, a stale frame or a silent browser
// releases all contacts before another action can take the device lease.
func (s *Server) servePreviewTouch(w http.ResponseWriter, r *http.Request, single bool) {
	if r.Method != http.MethodGet || s.runtime == nil || s.iosInput == nil || s.wdaControl() != nil {
		http.Error(w, "touch unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(1024)
	// A warm Android socket holds no device lease between gestures.
	for {
		if !s.previewGesture(r.Context(), conn, single) || !single {
			return
		}
	}
}

func (s *Server) previewGesture(ctx context.Context, conn *websocket.Conn, single bool) bool {
	var previous iosFrameRef
	var last [2]mnk.Point
	for !s.closing.Load() {
		idle := 2 * time.Second
		if single && previous.Seq == 0 {
			idle = 90 * time.Second
		}
		read, stop := context.WithTimeout(ctx, idle)
		kind, data, err := conn.Read(read)
		stop()
		if err != nil || kind != websocket.MessageText {
			return false
		}
		var event previewTouchEvent
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&event) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			return false
		}
		points, valid := event.contacts(single)
		if !valid {
			return false
		}
		start := previous.Seq == 0
		if start {
			if event.Type != "down" || !s.runtime.configOperations.TryRLock() {
				return false
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			defer s.runtime.configOperations.RUnlock()
			release, _, _ := s.runtime.devicePermission.tryAcquire("")
			if release == nil {
				return false
			}
			defer release()
		} else {
			if (event.Type != "move" && event.Type != "up") || event.Seq < previous.Seq {
				return false
			}
			previous.Seq = event.Seq
			if previous != event.iosFrameRef {
				return false
			}
		}
		check, stop := context.WithTimeout(ctx, time.Second)
		ready := s.iosPeerReady(check, event.Peer) && s.matchingIOSFrame(check, event.iosFrameRef, false) != 0
		stop()
		if !ready {
			return false
		}
		if start {
			// Releasing a previous contact can wait for the device. The
			// display may have rotated or stopped sharing in the meantime.
			if !s.recoverPreviewPointer(ctx, event.Peer) || s.matchingIOSFrame(ctx, event.iosFrameRef, false) == 0 {
				return false
			}
			session := coordinatePointerSession{runtime: s.runtime, pointer: s.iosInput}
			defer session.cancel()
		}
		if single {
			// Forward real motion without replaying an automated swipe or
			// its braking tail. Identical moves only renew the hold timeout.
			p := points[0]
			switch event.Type {
			case "down":
				err = s.iosInput.PointerDown(ctx, p.X, p.Y, mnk.ButtonLeft)
			case "move":
				if p != last[0] {
					err = s.iosInput.PointerMove(ctx, p.X, p.Y)
				}
			case "up":
				err = s.iosInput.PointerUp(ctx, p.X, p.Y)
			}
		} else if start {
			err = s.iosInput.PinchDown(ctx, points)
		} else {
			err = s.iosInput.movePinch(ctx, last, points, event.Type == "up")
		}
		last = points
		if err != nil || conn.Write(ctx, websocket.MessageText, []byte(event.Type)) != nil {
			return false
		}
		if event.Type == "up" {
			return true
		}
		previous = event.iosFrameRef
	}
	return false
}

// A short wheel burst can finish before the socket opens. Supply intermediate
// contacts even when the browser coalesces all motion into the final UP.
func (p *iosCaptureInput) movePinch(ctx context.Context, from, to [2]mnk.Point, lift bool) error {
	distance := 0.0
	for i, a := range from {
		distance = max(distance, math.Hypot(to[i].X-a.X, to[i].Y-a.Y))
	}
	steps := min(6, int(math.Ceil(distance/35)))
	for i := 1; i < steps; i++ {
		var pair [2]mnk.Point
		t := float64(i) / float64(steps)
		for j, a := range from {
			pair[j] = mnk.Point{X: a.X + t*(to[j].X-a.X), Y: a.Y + t*(to[j].Y-a.Y)}
		}
		if err := p.PinchMove(ctx, pair); err != nil {
			return err
		}
		if err := sleepWithContext(ctx, 10*time.Millisecond); err != nil {
			return err
		}
	}
	if lift {
		return p.PinchUp(ctx, to)
	}
	return p.PinchMove(ctx, to)
}
