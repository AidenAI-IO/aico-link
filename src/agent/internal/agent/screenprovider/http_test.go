package screenprovider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type stubProvider struct {
	meta      FrameMetadata
	data      []byte
	info      CaptureInfo
	err       error
	calls     int
	format    string
	quality   int
	cropBlack bool
	cropHint  CropHint
}

func (s *stubProvider) LatestFrameWithFormat(format string, quality int, cropBlack bool, hint CropHint) (*FrameMetadata, []byte, CaptureInfo, error) {
	s.calls++
	s.format = format
	s.quality = quality
	s.cropBlack = cropBlack
	s.cropHint = hint
	if s.err != nil {
		return nil, nil, CaptureInfo{}, s.err
	}
	meta := s.meta
	return &meta, append([]byte(nil), s.data...), CloneCaptureInfo(s.info), nil
}

func TestHTTPProviderFetchesFrame(t *testing.T) {
	frame := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < frame.Bounds().Dy(); y++ {
		for x := 0; x < frame.Bounds().Dx(); x++ {
			frame.SetRGBA(x, y, color.RGBA{R: uint8(x * 7), G: uint8(y * 11), B: uint8(x * y), A: 255})
		}
	}
	for _, tc := range []struct {
		format string
		encode func(io.Writer, image.Image) error
	}{
		{format: "png", encode: png.Encode},
		{format: "jpeg", encode: func(w io.Writer, img image.Image) error {
			return jpeg.Encode(w, img, &jpeg.Options{Quality: 90})
		}},
	} {
		t.Run(tc.format, func(t *testing.T) {
			var source bytes.Buffer
			if err := tc.encode(&source, frame); err != nil {
				t.Fatal(err)
			}
			decoded, _, err := image.Decode(bytes.NewReader(source.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			var want bytes.Buffer
			if err := jpeg.Encode(&want, decoded, &jpeg.Options{Quality: 20}); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != Path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if got := r.Header.Get(TaskIDHeader); got != "suite:task-1" {
					t.Errorf("task header = %q, want suite:task-1", got)
				}
				var req httpRequestBody
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if req.Format != "jpeg" || req.Quality != 20 || !req.CropBlack ||
					req.ScreenWidth != 2608 || req.ScreenHeight != 1200 {
					t.Errorf("unexpected request body: %+v", req)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"data": map[string]any{
						"meta": map[string]any{
							"seq":          7,
							"width":        frame.Bounds().Dx(),
							"height":       frame.Bounds().Dy(),
							"pixel_format": tc.format,
							"bytes":        source.Len(),
						},
						"capture_info": map[string]any{"capture_backend": "adb"},
						"image":        base64.StdEncoding.EncodeToString(source.Bytes()),
					},
				})
			}))
			defer server.Close()

			client := NewHTTP(server.URL, "suite:task-1")
			meta, data, info, err := client.LatestFrameWithFormat("jpeg", 0, true, CropHint{ScreenWidth: 2608, ScreenHeight: 1200})
			if err != nil {
				t.Fatalf("LatestFrameWithFormat() error = %v", err)
			}
			if meta == nil || meta.Seq != 7 || meta.Width != 32 || meta.PixelFormat != "jpeg" || meta.Bytes != uint64(len(data)) {
				t.Fatalf("unexpected metadata: %#v", meta)
			}
			if !bytes.Equal(data, want.Bytes()) {
				t.Fatal("agent did not receive the expected Q20 JPEG")
			}
			if info.Backend != "adb" {
				t.Fatalf("capture backend = %q, want adb", info.Backend)
			}
		})
	}
}

func TestHTTPProviderUsesDefaultTimeout(t *testing.T) {
	if DefaultTimeout != 30*time.Second {
		t.Fatalf("DefaultTimeout = %s, want 30s", DefaultTimeout)
	}
	client := NewHTTP("http://127.0.0.1:9", "")
	if client.httpClient == nil || client.httpClient.Timeout != DefaultTimeout {
		t.Fatalf("http client timeout = %v, want %s", client.httpClient, DefaultTimeout)
	}
	client = NewHTTPWithClient("http://127.0.0.1:9", "", nil)
	if client.httpClient == nil || client.httpClient.Timeout != DefaultTimeout {
		t.Fatalf("nil-client timeout = %v, want %s", client.httpClient, DefaultTimeout)
	}
}

func TestHTTPProviderMapsRemoteError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    false,
			"error": map[string]any{"code": "capture_failed", "message": "device offline"},
		})
	}))
	defer server.Close()

	_, _, _, err := NewHTTP(server.URL, "").LatestFrameWithFormat("jpeg", 80, false, CropHint{})
	if err == nil || !strings.Contains(err.Error(), "device offline") {
		t.Fatalf("error = %v, want device offline", err)
	}
}

func TestHandleHTTPServesProviderFrame(t *testing.T) {
	provider := &stubProvider{
		meta: FrameMetadata{Seq: 3, Width: 4, Height: 5, PixelFormat: "jpeg", Bytes: 4},
		data: []byte("jpeg"),
		info: CaptureInfo{Backend: "frame_service"},
	}
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"format":"jpeg","quality":80,"crop_black":true,"minimal_width":100}`))
	rec := httptest.NewRecorder()
	HandleHTTP(rec, req, provider)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	if provider.calls != 1 || provider.format != "jpeg" || provider.quality != 80 || !provider.cropBlack || provider.cropHint.MinimalWidth != 100 {
		t.Fatalf("unexpected provider call: %+v", provider)
	}
	body, _ := io.ReadAll(rec.Body)
	var parsed httpResponseBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !parsed.OK || parsed.Data.Meta.Width != 4 || parsed.Data.CaptureInfo.Backend != "frame_service" {
		t.Fatalf("unexpected response: %+v", parsed)
	}
	decoded, err := base64.StdEncoding.DecodeString(parsed.Data.Image)
	if err != nil || string(decoded) != "jpeg" {
		t.Fatalf("image = %q err=%v", string(decoded), err)
	}
}

func TestHandleHTTPSanitizesUntrustedFormat(t *testing.T) {
	provider := &stubProvider{
		meta: FrameMetadata{Seq: 1, Width: 1, Height: 1, PixelFormat: "jpeg"},
		data: []byte("jpeg"),
	}
	body, err := json.Marshal(map[string]any{"format": `jpeg","evil":true`, "quality": 80})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	HandleHTTP(rec, req, provider)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	if provider.format != "jpeg" {
		t.Fatalf("format = %q, want jpeg", provider.format)
	}
}
