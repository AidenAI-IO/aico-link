package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
)

type playbackVolumeClient interface {
	SetPlaybackVolume(volume int) error
	GetPlaybackVolume() (int, error)
}

// AudioVolumeTool gets or sets audio_service playback volume.
type AudioVolumeTool struct {
	client playbackVolumeClient
	mu     sync.Mutex
}

func NewAudioVolumeTool(socketPath string) *AudioVolumeTool {
	return &AudioVolumeTool{client: NewAudioServiceClient(socketPath)}
}

func (t *AudioVolumeTool) Name() string { return "audio_volume" }

func (t *AudioVolumeTool) Description() string {
	return `Control Aico speaker/TTS playback, not phone volume. Use volume for an absolute level or delta for a relative change, never both. Omit both to read the current level. Returns the resulting volume.`
}

func (t *AudioVolumeTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"volume": rangedIntegerArgSchema("Absolute playback volume.", 0, 100),
		"delta":  rangedIntegerArgSchema("Signed change in volume points. The resulting volume is limited to 0–100.", -100, 100),
	})
}

func (t *AudioVolumeTool) Call(ctx context.Context, input string) (string, error) {
	var args struct {
		Volume *int `json:"volume"`
		Delta  *int `json:"delta"`
	}

	trimmed := strings.TrimSpace(input)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return toolErrorResultf(ctx, CodeInvalidArguments, "invalid input: %v. Expected an integer volume or delta, or {} to read the current volume", err), nil
		}
	}

	if args.Volume != nil && args.Delta != nil {
		return toolErrorResultString(ctx, CodeInvalidArguments, "specify volume or delta, not both"), nil
	}
	if args.Volume != nil && (*args.Volume < 0 || *args.Volume > 100) {
		return toolErrorResultString(ctx, CodeInvalidArguments, "volume must be between 0 and 100"), nil
	}
	if args.Delta != nil && (*args.Delta < -100 || *args.Delta > 100) {
		return toolErrorResultString(ctx, CodeInvalidArguments, "delta must be between -100 and 100"), nil
	}

	// The service serializes individual writes. Keep the initial read for
	// relative changes, the write and its readback together across workers.
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if args.Delta != nil && *args.Delta != 0 {
		current, err := t.client.GetPlaybackVolume()
		if err != nil {
			return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
		}
		target := min(100, max(0, current+*args.Delta))
		args.Volume = &target
	}
	if args.Volume != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := t.client.SetPlaybackVolume(*args.Volume); err != nil {
			return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
		}
	}

	volume, err := t.client.GetPlaybackVolume()
	if err != nil {
		return toolErrorResultf(ctx, CodeToolExecutionFailed, "%v", err), nil
	}

	result := struct {
		Volume int `json:"volume"`
	}{
		Volume: volume,
	}
	out, _ := json.Marshal(result)
	return string(out), nil
}
