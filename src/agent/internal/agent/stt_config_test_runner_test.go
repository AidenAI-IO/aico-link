package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenRouterSTTSelectsUploadFormat(t *testing.T) {
	const wav = "RIFF test audio"
	for _, tc := range []struct {
		name      string
		baseURL   string
		path      string
		useNewAPI bool
		gateway   bool
	}{
		{name: "official", path: defaultOpenRouterSTTBaseURL + "/audio/transcriptions"},
		{name: "gateway by base_url", baseURL: "https://relay.test/v1", path: "https://relay.test/v1/audio/transcriptions", gateway: true},
		{name: "gateway by flag", baseURL: " https://relay.test/v1/ ", path: "https://relay.test/v1/audio/transcriptions", useNewAPI: true, gateway: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != tc.path || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Fatalf("unexpected request method, URL or authorization: %s %s", r.Method, r.URL)
				}
				if tc.gateway {
					if err := r.ParseMultipartForm(1024); err != nil {
						t.Fatal(err)
					}
					f, _, err := r.FormFile("file")
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					body, err := io.ReadAll(f)
					if err != nil || string(body) != wav || r.FormValue("model") != defaultOpenRouterSTTModel || r.FormValue("language") != "zh" {
						t.Fatalf("unexpected multipart fields or recording: %q, %v", body, err)
					}
				} else {
					var body openRouterSTTRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					if r.Header.Get("Content-Type") != "application/json" || body.InputAudio.Data != base64.StdEncoding.EncodeToString([]byte(wav)) ||
						body.InputAudio.Format != "wav" || body.Model != defaultOpenRouterSTTModel || body.Language != "zh" {
						t.Fatalf("unexpected JSON transcription request: %+v", body)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"text":"recognized"}`))}, nil
			})}
			cfg := Config{
				STT: STTConfig{Provider: "speech"},
				STTProviders: map[string]STTProvider{
					"speech": {Type: "openrouter", APIKey: "test-key", BaseURL: tc.baseURL, UseNewAPI: tc.useNewAPI},
				},
			}
			resolveSTTProvider(&cfg)
			definition, _ := lookupSTTProviderDefinition(cfg.STT.Provider)
			stt, err := definition.build(cfg, ProxyConfig{}, client, "zh")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := stt.TranscribeWAV([]byte(wav)); err != nil || got != "recognized" {
				t.Fatalf("TranscribeWAV = %q, %v", got, err)
			}
		})
	}
}

func TestRunSTTTranscriptionTestUsesRequestOverrides(t *testing.T) {
	errCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(format string, args ...any) {
			errCh <- fmt.Errorf(format, args...)
			http.Error(w, "bad request", http.StatusBadRequest)
		}

		if r.Method != http.MethodPost {
			fail("method = %s, want POST", r.Method)
			return
		}
		if r.URL.Path != "/audio/transcriptions" {
			fail("path = %s, want /audio/transcriptions", r.URL.Path)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-stt-test" {
			fail("authorization = %q, want Bearer sk-stt-test", got)
			return
		}
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			fail("parse multipart form: %v", err)
			return
		}
		if model := r.FormValue("model"); model != "whisper-1" {
			fail("model = %q, want whisper-1", model)
			return
		}
		if language := r.FormValue("language"); language != "en" {
			fail("language = %q, want en", language)
			return
		}

		errCh <- nil
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"test transcript"}`))
	}))
	defer server.Close()

	result, err := RunSTTTranscriptionTest(context.Background(), Config{}, STTTranscriptionTestRequest{
		Provider: "openai-whisper",
		APIKey:   "sk-stt-test",
		Model:    "whisper-1",
		BaseURL:  server.URL,
		Language: "en",
		WAVData:  []byte("RIFF wav data"),
	})
	select {
	case handlerErr := <-errCh:
		if handlerErr != nil {
			t.Fatal(handlerErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for STT test handler")
	}
	if err != nil {
		t.Fatalf("RunSTTTranscriptionTest() error = %v", err)
	}
	if result.Provider != "openai-whisper" {
		t.Fatalf("provider = %q, want openai-whisper", result.Provider)
	}
	if result.Transcript != "test transcript" {
		t.Fatalf("transcript = %q, want test transcript", result.Transcript)
	}
}

func TestRunSTTTranscriptionTestRequiresProvider(t *testing.T) {
	_, err := RunSTTTranscriptionTest(context.Background(), Config{}, STTTranscriptionTestRequest{
		WAVData: []byte("RIFF wav data"),
	})
	if err == nil || err.Error() != "stt.provider is required" {
		t.Fatalf("error = %v, want stt.provider is required", err)
	}
}

func TestRunSTTTranscriptionTestRequiresAudio(t *testing.T) {
	_, err := RunSTTTranscriptionTest(context.Background(), Config{
		STT: STTConfig{
			Provider: "openai-whisper",
		},
	}, STTTranscriptionTestRequest{})
	if err == nil || err.Error() != "audio data is required" {
		t.Fatalf("error = %v, want audio data is required", err)
	}
}

func TestRunSTTProviderTestUsesRuntimeDefaultEndpoint(t *testing.T) {
	cfg := Config{
		STTProviders: map[string]STTProvider{
			"qwen-main": {
				Type:   "qwen-asr",
				APIKey: "test-key",
			},
		},
	}
	result, err := RunSTTProviderTest(context.Background(), cfg, STTTranscriptionTestRequest{
		Provider: "qwen-main",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("RunSTTProviderTest() error = %v", err)
	}
	if result.Provider != "qwen-asr" {
		t.Fatalf("provider = %q, want qwen-asr", result.Provider)
	}
}

func TestOpenRouterSTTTestSelectsEndpointAfterGatewayResolution(t *testing.T) {
	const gatewayURL = "https://relay.test/v1"
	cfg := Config{
		STT: STTConfig{Provider: "gateway"},
		STTProviders: map[string]STTProvider{
			"gateway": {Type: "openrouter", BaseURL: gatewayURL, APIKey: "relay-key", UseNewAPI: true},
		},
	}
	resolveSTTProvider(&cfg)

	official := cfg
	applySTTTranscriptionTestRequest(&official, STTTranscriptionTestRequest{Provider: "openrouter"})
	client, err := NewSTTClientFromConfig(official)
	if err != nil {
		t.Fatalf("official provider test could not build its client: %v", err)
	}
	if got, ok := client.(*OpenRouterSTT); !ok || got.baseURL != defaultOpenRouterSTTBaseURL || got.apiKey != "" {
		t.Fatal("bare OpenRouter test did not use the official endpoint without the gateway credential")
	}

	applySTTTranscriptionTestRequest(&cfg, STTTranscriptionTestRequest{Provider: "gateway"})
	if !cfg.STT.UseNewAPI || cfg.STT.BaseURL != gatewayURL || cfg.STT.APIKey != "relay-key" {
		t.Fatal("named gateway test did not retain the gateway settings")
	}
}

func TestRunSTTProviderTestAcceptsTencentWithoutAppID(t *testing.T) {
	result, err := RunSTTProviderTest(context.Background(), Config{}, STTTranscriptionTestRequest{
		Provider:  "tencent-asr",
		SecretID:  "test-id",
		SecretKey: "test-key",
		Region:    "ap-shanghai",
		Language:  "zh",
	})
	if err != nil {
		t.Fatalf("RunSTTProviderTest() error = %v", err)
	}
	if result.Provider != "tencent-asr" {
		t.Fatalf("provider = %q, want tencent-asr", result.Provider)
	}
}
