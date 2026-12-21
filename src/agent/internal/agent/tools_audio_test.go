package agent

import (
	"context"
	"testing"
)

type fakePlaybackVolumeClient struct {
	volume int
	sets   []int
	getErr error
	setErr error
}

func (f *fakePlaybackVolumeClient) SetPlaybackVolume(volume int) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.volume = volume
	f.sets = append(f.sets, volume)
	return nil
}

func (f *fakePlaybackVolumeClient) GetPlaybackVolume() (int, error) {
	if f.getErr != nil {
		return 0, f.getErr
	}
	return f.volume, nil
}

func TestAudioVolumeToolGet(t *testing.T) {
	tool := &AudioVolumeTool{client: &fakePlaybackVolumeClient{volume: 55}}

	out, err := tool.Call(context.Background(), `{}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if out != `{"volume":55}` {
		t.Fatalf("Call() = %q, want current volume JSON", out)
	}
}

func TestAudioVolumeToolSet(t *testing.T) {
	client := &fakePlaybackVolumeClient{volume: 55}
	tool := &AudioVolumeTool{client: client}

	out, err := tool.Call(context.Background(), `{"volume":70}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if len(client.sets) != 1 || client.sets[0] != 70 {
		t.Fatalf("set calls = %v, want [70]", client.sets)
	}
	if out != `{"volume":70}` {
		t.Fatalf("Call() = %q, want updated volume JSON", out)
	}
}

func TestAudioVolumeToolConcurrentReadback(t *testing.T) {
	tool := &AudioVolumeTool{client: &fakePlaybackVolumeClient{}}
	for _, input := range []string{`{"volume":20}`, `{"volume":80}`} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			out, err := tool.Call(t.Context(), input)
			if err != nil || out != input {
				t.Fatalf("set %s, read back %q, err = %v", input, out, err)
			}
		})
	}
}

func TestAudioVolumeToolConcurrentAdjustments(t *testing.T) {
	client := &fakePlaybackVolumeClient{volume: 55}
	tool := &AudioVolumeTool{client: client}
	t.Cleanup(func() {
		if client.volume != 50 {
			t.Errorf("volume = %d, want both adjustments applied (50)", client.volume)
		}
	})
	for _, input := range []string{`{"delta":5}`, `{"delta":-10}`} {
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			ctx, _ := WithToolError(t.Context())
			if out, err := tool.Call(ctx, input); err != nil || ToolErrorFromContext(ctx) != nil {
				t.Fatalf("adjust %s: output = %q, err = %v", input, out, err)
			}
		})
	}
}

func TestAudioVolumeToolClampsAdjustments(t *testing.T) {
	for input, want := range map[string]string{`{"delta":-60}`: `{"volume":0}`, `{"delta":60}`: `{"volume":100}`} {
		tool := &AudioVolumeTool{client: &fakePlaybackVolumeClient{volume: 55}}
		if out, err := tool.Call(t.Context(), input); err != nil || out != want {
			t.Fatalf("adjust %s: output = %q, err = %v, want %s", input, out, err, want)
		}
	}
}

func TestAudioVolumeToolRejectsInvalidChanges(t *testing.T) {
	for input, want := range map[string]string{
		`{"volume":101}`:            "volume must be between 0 and 100",
		`{"delta":-101}`:            "delta must be between -100 and 100",
		`{"volume":40,"delta":-10}`: "specify volume or delta, not both",
	} {
		client := &fakePlaybackVolumeClient{volume: 55}
		tool := &AudioVolumeTool{client: client}
		ctx, _ := WithToolError(t.Context())
		out, err := tool.Call(ctx, input)
		if err != nil || out != want {
			t.Fatalf("Call(%s) = %q, err = %v, want %q", input, out, err, want)
		}
		if got := ToolErrorFromContext(ctx); got == nil || got.Code != CodeInvalidArguments || got.Message != out {
			t.Fatalf("Call(%s): ToolError = %+v, want invalid_arguments with output message", input, got)
		}
		if len(client.sets) != 0 {
			t.Fatalf("Call(%s): set calls = %v, want none", input, client.sets)
		}
	}
}
