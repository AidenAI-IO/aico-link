package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aico-agent/internal/agent/screen"
	"aico-agent/internal/agent/screenprovider"
)

type fakeScreenCaptureSource struct {
	latestFrameCalls           int
	latestFrameWithFormatCalls int
	latestFrameFn              func() (*frameMetadata, []byte, error)
	latestFrameWithFormatFn    func(format string, quality int, cropBlack bool, hint screenprovider.CropHint) (*frameMetadata, []byte, error)
	lastCaptureInfo            screenCaptureInfo
}

func (f *fakeScreenCaptureSource) LatestFrame() (*frameMetadata, []byte, error) {
	f.latestFrameCalls++
	if f.latestFrameFn == nil {
		return nil, nil, errors.New("LatestFrame not configured")
	}
	return f.latestFrameFn()
}

func (f *fakeScreenCaptureSource) LatestFrameWithFormat(format string, quality int, cropBlack bool, hint screenprovider.CropHint) (*frameMetadata, []byte, error) {
	f.latestFrameWithFormatCalls++
	if f.latestFrameWithFormatFn == nil {
		return nil, nil, errors.New("LatestFrameWithFormat not configured")
	}
	return f.latestFrameWithFormatFn(format, quality, cropBlack, hint)
}

func (f *fakeScreenCaptureSource) LastCaptureInfo() screenCaptureInfo {
	return cloneScreenCaptureInfo(f.lastCaptureInfo)
}

func TestCoordinateDebugScreenshotReusesSharedScreenCaptureClientFallbackState(t *testing.T) {
	primary := &fakeScreenCaptureSource{
		latestFrameWithFormatFn: func(format string, quality int, cropBlack bool, hint screenprovider.CropHint) (*frameMetadata, []byte, error) {
			return nil, nil, errors.New("frame service: SERVICE_RECOVERING")
		},
	}
	fallback := &fakeScreenCaptureSource{
		latestFrameWithFormatFn: func(format string, quality int, cropBlack bool, hint screenprovider.CropHint) (*frameMetadata, []byte, error) {
			return &frameMetadata{
				Seq:          1,
				Width:        2,
				Height:       1,
				SourceWidth:  2,
				SourceHeight: 1,
				CropWidth:    2,
				CropHeight:   1,
				PixelFormat:  "jpeg",
			}, []byte("jpeg"), nil
		},
		lastCaptureInfo: screenCaptureInfo{Backend: "adb"},
	}

	server := &Server{
		runtime:             &Runtime{config: Config{}},
		screenCaptureClient: newScreenCaptureClient(primary, fallback),
	}

	options := coordinateDebugScreenshotOptions{CropBlackBars: true}
	for i := 0; i < 2; i++ {
		result, err := server.captureCoordinateDebugScreenshot(context.Background(), options)
		if err != nil {
			t.Fatalf("captureCoordinateDebugScreenshot() #%d error = %v", i+1, err)
		}
		if result == nil || result.CaptureBackend != "adb" {
			t.Fatalf("captureCoordinateDebugScreenshot() #%d backend = %#v, want adb", i+1, result)
		}
		if result.Data != base64.StdEncoding.EncodeToString([]byte("jpeg")) {
			t.Fatalf("captureCoordinateDebugScreenshot() #%d data = %q", i+1, result.Data)
		}
	}

	if primary.latestFrameWithFormatCalls != 1 {
		t.Fatalf("primary calls = %d, want 1 after sticky fallback reuse", primary.latestFrameWithFormatCalls)
	}
	if fallback.latestFrameWithFormatCalls != 2 {
		t.Fatalf("fallback calls = %d, want 2", fallback.latestFrameWithFormatCalls)
	}
}

func TestCoordinateDebugGrounding(t *testing.T) {
	state := &screen.ScreenState{}
	client := &inlineScreenshotClient{
		fakeScreenshotFrameClient: &fakeScreenshotFrameClient{
			meta: frameMetadata{
				Width: 100, Height: 200, PixelFormat: "jpeg",
				SourceWidth: 300, SourceHeight: 200, CropX: 100, CropWidth: 100, CropHeight: 200,
			},
			data: []byte("plain"),
		},
		pair: &screenprovider.GroundedFrame{
			JPEG: []byte("marked"), Elements: []uiGroundingElement{{ID: 1}},
		},
	}
	server := &Server{runtime: &Runtime{tools: &ToolSet{screen: state}}, screenCaptureClient: client}
	handler := server.Handler()
	capture := func(body, wantImage string) *screenshotGrounding {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/debug/coordinate/screenshot", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var result coordinateDebugScreenshotResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("capture: %d %s", rec.Code, rec.Body)
		}
		if result.Data != base64.StdEncoding.EncodeToString([]byte(wantImage)) || result.SourceWidth != 300 ||
			result.SourceActiveArea == nil || result.SourceActiveArea.X != 100 {
			t.Fatalf("unexpected image or mapping: %+v", result)
		}
		return result.Grounding
	}
	if g := capture(`{}`, "plain"); g != nil || client.requests != 0 {
		t.Fatal("plain preview requested grounding")
	}
	if g := capture(`{"grounding":true}`, "marked"); g == nil || len(g.Elements) != 1 {
		t.Fatalf("grounding = %+v", g)
	}
	client.pair = &screenprovider.GroundedFrame{Error: "detector busy"}
	if g := capture(`{"grounding":true}`, "plain"); g == nil || !strings.Contains(g.Error, "detector busy") {
		t.Fatalf("grounding failure = %+v", g)
	}
	if _, _, ok := state.ScreenshotDimensions(); ok || state.MappingState().Width != 0 || client.calls != 3 {
		t.Fatal("debug preview replaced the Agent observation or recaptured the frame")
	}
}

func TestProviderScreenshotUsesReportedPhoneWidthWhenRequestOmitsHint(t *testing.T) {
	screenState := &screen.ScreenState{}
	screenState.UpdatePhoneScreenInfo(screen.PhoneScreenInfo{
		WidthPixels:  intPtr(1200),
		HeightPixels: intPtr(2608),
	})

	provider := &fakeScreenshotFrameClient{
		meta: frameMetadata{
			Width:       498,
			Height:      1080,
			PixelFormat: "jpeg",
		},
		data: []byte("jpeg"),
	}
	server := &Server{
		runtime:             &Runtime{tools: &ToolSet{screen: screenState}},
		screenCaptureClient: provider,
	}

	rec := postProviderScreenshot(t, server, `{"format":"jpeg","crop_black":true,"minimal_width":0}`)
	if rec.Code != 200 {
		t.Fatalf("unexpected status: %d body=%s", rec.Code, rec.Body.String())
	}
	if provider.cropHint.ScreenWidth != 1200 || provider.cropHint.ScreenHeight != 2608 {
		t.Fatalf("crop hint = %+v, want reported 1200x2608 screen", provider.cropHint)
	}
}
