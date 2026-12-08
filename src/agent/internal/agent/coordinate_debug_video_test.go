package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aico-agent/internal/agent/mnk"
	"aico-agent/internal/agent/screen"
)

func TestCoordinateDebugVideoOptionsAndUnavailableService(t *testing.T) {
	server := &Server{}
	for _, test := range []struct {
		method, query string
		status        int
	}{
		{http.MethodPost, "", http.StatusMethodNotAllowed},
		{http.MethodGet, "?fps=0", http.StatusBadRequest},
		{http.MethodGet, "?fps=61", http.StatusBadRequest},
		{http.MethodGet, "?fps=abc", http.StatusBadRequest},
		{http.MethodGet, "?quality=101", http.StatusBadRequest},
		{http.MethodGet, "?fps=15&fps=30", http.StatusBadRequest},
		{http.MethodGet, "?control=yes", http.StatusBadRequest},
		{http.MethodGet, "?control=1&control=0", http.StatusBadRequest},
		{http.MethodGet, "", http.StatusServiceUnavailable},
	} {
		recorder := httptest.NewRecorder()
		server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(test.method, "/api/coordinate-debug/video"+test.query, nil))
		if recorder.Code != test.status {
			t.Errorf("%s %s: got %d, want %d", test.method, test.query, recorder.Code, test.status)
		}
	}
}

func TestCoordinateDebugVideoControlCarriesDetectedPhoneGeometry(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 128, 72))
	draw.Draw(img, image.Rect(44, 0, 84, 72), image.NewUniform(color.White), image.Point{}, draw.Src)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	socket := startFakeFrameServiceSocket(t, func(map[string]any) (string, []byte) {
		body, _ := json.Marshal(map[string]any{"method": "video_stream", "status": "OK", "frame": map[string]any{
			"seq": "42", "width": 128, "height": 72, "source_width": 128, "source_height": 72,
			"crop_width": 128, "crop_height": 72, "pixel_format": "jpeg", "bytes": encoded.Len(),
		}})
		return string(body), encoded.Bytes()
	})
	state := &screen.ScreenState{}
	width, height := 400, 720
	state.UpdatePhoneScreenInfo(screen.PhoneScreenInfo{WidthPixels: &width, HeightPixels: &height})
	state.Update(640, 480)
	touchpad := mnk.NewTouchpadHIDProvider(nil, nil, nil, state, "qwerty", nil)
	touchpad.SetTouchpadTurn(mnk.TouchpadTurnedLeft)
	turn := &touchpadTurnCorrector{provider: touchpad, landscapeTurn: mnk.TouchpadTurnedLeft}
	server := &Server{runtime: &Runtime{config: Config{HID: HIDConfig{FrameSocket: socket}},
		tools: &ToolSet{screen: state, mnkProvider: touchpad, touchpadTurn: turn}}}
	w := httptest.NewRecorder()
	server.handleCoordinateDebugVideo(w, httptest.NewRequest(http.MethodGet, "/api/coordinate-debug/video?control=1", nil))
	part, err := multipart.NewReader(w.Body, "aico-frame").NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if part.Header.Get("X-Frame-Active-X") != "44" || part.Header.Get("X-Frame-Active-Width") != "40" ||
		part.Header.Get("X-Frame-Source-Width") != "128" || part.Header.Get("X-Frame-Crop-Width") != "128" {
		t.Fatalf("wrong frame geometry: %v", part.Header)
	}
	if part.Header.Get("X-Frame-Touchpad-Turn") != "0" || touchpad.TouchpadTurn() != mnk.TouchpadUpright {
		t.Fatalf("portrait video must clear landscape calibration: %v", part.Header)
	}
	if width, height, _ := state.Dimensions(); width != 640 || height != 480 {
		t.Fatalf("video must not overwrite screenshot calibration: %dx%d", width, height)
	}
}

func TestCoordinateDebugVideoStreamsMultipartFrames(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	socket := startFakeFrameServiceSocket(t, func(request map[string]any) (string, []byte) {
		if request["method"] != "video_stream" || request["fps"] != float64(15) || request["quality"] != float64(70) {
			t.Errorf("unexpected request: %v", request)
		}
		return `{"method":"video_stream","status":"OK","frame":{"seq":"9","width":1920,"height":1080,"pixel_format":"jpeg","bytes":"4"}}`, jpeg
	})
	server := &Server{runtime: &Runtime{config: Config{HID: HIDConfig{FrameSocket: socket}}}}
	recorder := httptest.NewRecorder()
	server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(http.MethodGet, "/api/coordinate-debug/video?fps=15&quality=70", nil))
	if recorder.Code != http.StatusOK || !recorder.Flushed {
		t.Fatalf("stream not flushed: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	media, params, err := mime.ParseMediaType(recorder.Header().Get("Content-Type"))
	if err != nil || media != "multipart/x-mixed-replace" || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected stream headers: %v %v", recorder.Header(), err)
	}
	part, err := multipart.NewReader(recorder.Body, params["boundary"]).NextPart()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(part)
	if string(data) != string(jpeg) || part.Header.Get("X-Frame-Seq") != "9" || part.Header.Get("X-Frame-Width") != "1920" {
		t.Fatalf("unexpected JPEG part: %x %v", data, part.Header)
	}
}

func TestCoordinateDebugVideoReportsRecoveryBeforeStartingHTTPStream(t *testing.T) {
	socket := startFakeFrameServiceSocket(t, func(map[string]any) (string, []byte) {
		body, _ := json.Marshal(map[string]string{"method": "video_stream", "status": "SERVICE_RECOVERING"})
		return string(body), nil
	})
	server := &Server{runtime: &Runtime{config: Config{HID: HIDConfig{FrameSocket: socket}}}}
	recorder := httptest.NewRecorder()
	server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(http.MethodGet, "/api/coordinate-debug/video", nil))
	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "SERVICE_RECOVERING") {
		t.Fatalf("unexpected recovery response: %d %s", recorder.Code, recorder.Body.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	recorder = httptest.NewRecorder()
	server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(http.MethodGet, "/api/coordinate-debug/video", nil).WithContext(ctx))
	if recorder.Body.Len() != 0 {
		t.Fatal("canceled request should not write an error response")
	}
}

func TestCoordinateDebugVideoRejectsInvalidFirstFrameWithoutRetryableStatus(t *testing.T) {
	const valid = `{"method":"video_stream","status":"OK","frame":{"width":1920,"height":1080,"pixel_format":"jpeg","bytes":"4"}}`
	for _, scenario := range []string{"invalid JPEG", "size mismatch", "unexpected method", "invalid JSON"} {
		t.Run(scenario, func(t *testing.T) {
			socket := startFakeFrameServiceSocket(t, func(map[string]any) (string, []byte) {
				header := valid
				jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
				switch scenario {
				case "invalid JPEG":
					jpeg[0] = 0
				case "size mismatch":
					header = strings.Replace(header, `"bytes":"4"`, `"bytes":"5"`, 1)
				case "unexpected method":
					header = strings.Replace(header, "video_stream", "latest_frame", 1)
				case "invalid JSON":
					header = "{"
				}
				return header, jpeg
			})
			server := &Server{runtime: &Runtime{config: Config{HID: HIDConfig{FrameSocket: socket}}}}
			recorder := httptest.NewRecorder()
			server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(http.MethodGet, "/api/coordinate-debug/video", nil))
			if recorder.Code != http.StatusUnprocessableEntity || recorder.Flushed {
				t.Fatalf("invalid frame must stop playback before starting the stream: status=%d body=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}
