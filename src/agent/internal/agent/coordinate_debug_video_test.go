package agent

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
		{http.MethodGet, "", http.StatusServiceUnavailable},
	} {
		recorder := httptest.NewRecorder()
		server.handleCoordinateDebugVideo(recorder, httptest.NewRequest(test.method, "/api/coordinate-debug/video"+test.query, nil))
		if recorder.Code != test.status {
			t.Errorf("%s %s: got %d, want %d", test.method, test.query, recorder.Code, test.status)
		}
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
