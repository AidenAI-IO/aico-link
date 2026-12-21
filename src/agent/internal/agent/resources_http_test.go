package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agenttask"
	"aico-agent/internal/mcu"
	"github.com/tmc/langchaingo/llms"
)

func TestResourceCPUAndMemory(t *testing.T) {
	cpu := parseResourceCPU("cpu 100 20 30 400 10 5 6 7 80 10\ncpu0 1 2 3 4\n")
	if cpu == nil || cpu.Total != 578 || cpu.Idle != 410 {
		t.Fatalf("CPU must count iowait as idle and exclude duplicate guest ticks: %+v", cpu)
	}
	for _, input := range []string{"", "cpu0 1 2 3 4", "cpu 1 2 3 bad"} {
		if parseResourceCPU(input) != nil {
			t.Fatalf("accepted invalid CPU sample %q", input)
		}
	}
	memory := resourceMemory(parseResourceMeminfo("MemTotal: 1024 kB\nMemFree: 100 kB\nMemAvailable: 256 kB\n"))
	if memory == nil || memory.TotalBytes != 1048576 || memory.UsedBytes != 786432 {
		t.Fatalf("memory must use MemAvailable rather than MemFree: %+v", memory)
	}
	for _, input := range []string{"", "MemTotal: 1024 kB", "MemTotal: 1 kB\nMemAvailable: 2 kB", "MemTotal: 100 kB\nMemAvailable: bad kB"} {
		if resourceMemory(parseResourceMeminfo(input)) != nil {
			t.Fatalf("accepted invalid memory sample %q", input)
		}
	}
}

func TestResourceCMA(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  uint64
	}{
		// CONFIG_CMA_INACTIVE leaves CmaFree at zero; CmaAllocated is authoritative.
		{"CmaTotal: 1024 kB\nCmaAllocated: 256 kB\nCmaReleased: 768 kB\nCmaFree: 0 kB", 256 * 1024},
		{"CmaTotal: 1024 kB\nCmaFree: 768 kB", 256 * 1024},
	} {
		if got := resourceCMA(parseResourceMeminfo(tc.input)); got == nil || got.TotalBytes != 1024*1024 || got.UsedBytes != tc.want {
			t.Fatalf("CMA %q = %+v, want %d used", tc.input, got, tc.want)
		}
	}
	for _, input := range []string{"", "CmaTotal: 0 kB\nCmaFree: 0 kB", "CmaTotal: 1024 kB", "CmaTotal: 1 kB\nCmaAllocated: 2 kB", "CmaTotal: 1 kB\nCmaFree: 2 kB"} {
		if resourceCMA(parseResourceMeminfo(input)) != nil {
			t.Fatalf("accepted invalid CMA sample %q", input)
		}
	}
}

func TestResourceNPU(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  float64
	}{
		{"NPU load:  9%\n", 9},
		{"NPU load:   %\n", 0},
		{"NPU load: Core0: 20%, Core1: 60%, Core2:  %", 80.0 / 3},
	} {
		if got := parseResourceNPU(tc.input); got == nil || *got != tc.want {
			t.Fatalf("parse %q = %v, want %v", tc.input, got, tc.want)
		}
	}
	for _, input := range []string{"", "NPU load: unavailable", "NPU load: 101%", "other: 12%"} {
		if parseResourceNPU(input) != nil {
			t.Fatalf("accepted invalid NPU sample %q", input)
		}
	}
}

func TestResourceDiskPaths(t *testing.T) {
	mounts := "/dev/root / ext4 rw 0 0\nproc /proc proc rw 0 0\n/dev/mmcblk0p9 /userdata ext4 rw 0 0\n/dev/mmcblk1p1 /mnt/sd\\040card vfat rw 0 0\n/dev/mmcblk0p9 /userdata ext4 rw 0 0\n/dev/mmcblk0p9 /home ext4 rw 0 0\n/dev/mmcblk0p9 /root ext4 rw 0 0\nhost:/share /network nfs rw 0 0"
	if got := resourceDiskPaths(mounts); !reflect.DeepEqual(got, []string{"/", "/userdata", "/mnt/sd card"}) {
		t.Fatalf("disk paths = %v", got)
	}
}

func TestAicoStatusInGUIAndBackgroundWorkers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AICO_MCU_SERVICE_SOCKET", filepath.Join(dir, "missing.sock"))
	oldMeminfo := resourceMeminfoPath
	resourceMeminfoPath = filepath.Join(dir, "meminfo")
	t.Cleanup(func() { resourceMeminfoPath = oldMeminfo })
	if err := os.WriteFile(resourceMeminfoPath, []byte("MemTotal: 1024 kB\nMemAvailable: 256 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []agenttask.Kind{agenttask.KindGUI, agenttask.KindBackground} {
		t.Run(string(kind), func(t *testing.T) {
			cfg := withTestConfigDir(t, Config{Model: ModelConfig{Provider: "fake"}})
			model := &scriptedModel{responses: []*llms.ContentResponse{
				toolCallResponse("status-1", "aico_status", `{}`),
				contentResponse("75% of memory is in use."),
			}}
			rt := NewRuntimeWithDeps(cfg, &testModelResolver{model: model}, NewMemoryManager(""),
				NewBuiltinToolSetFromConfig(cfg, ProxyConfig{}), NewSkillIndex())
			t.Cleanup(func() { _ = rt.Close() })
			task := agenttask.Request{Kind: kind, Prompt: "Check Aico Link memory."}
			if kind == agenttask.KindBackground {
				task = rt.BackgroundWorkerRequest(task.Prompt)
			}
			if _, err := rt.RunWorker(t.Context(), "task-status", RunRequest{Input: task.Prompt, Worker: &task}); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(modelToolNames(model.tools[0]), "aico_status") {
				t.Fatalf("status unavailable to %s worker", kind)
			}
			if len(model.messages) < 2 || !runtimeModelCallToolResponseContains(model.messages[1], `"used_percent":75`) ||
				!runtimeModelCallToolResponseContains(model.messages[1], `"battery":null`) {
				t.Fatalf("worker did not receive memory usage with missing MCU: %+v", model.messages)
			}
		})
	}
}

func TestAicoStatusRequiresEmptyObject(t *testing.T) {
	for _, input := range []string{"", " \n", "null", "[]", `{"target":"phone"}`} {
		ctx, _ := WithToolError(t.Context())
		_, err := (AicoStatusTool{}).Call(ctx, input)
		if got := ToolErrorFromContext(ctx); err != nil || got == nil || got.Code != CodeInvalidArguments {
			t.Fatalf("Call(%q): tool error = %+v, err = %v, want invalid arguments", input, got, err)
		}
	}
}

func TestAicoStatusCounterDeltas(t *testing.T) {
	start := time.Now()
	before := resourceSnapshot{
		sampledAt: start, SampledAtMS: 1000, CPU: &resourceCPU{Total: 120, Idle: 30},
		WiFi: []resourceWiFi{{Name: "wlan0", Index: 1, RXBytes: new(uint64(50)), TXBytes: new(uint64(100))}},
	}
	// A wall clock adjustment must not change the measured 250 ms interval.
	current := resourceSnapshot{
		sampledAt: start.Add(250 * time.Millisecond), SampledAtMS: 61250, CPU: &resourceCPU{Total: 140, Idle: 35},
		WiFi: []resourceWiFi{{Name: "wlan0", Index: 1, RXBytes: new(uint64(100)), TXBytes: new(uint64(10))}},
	}
	status := aicoStatus(before, current)
	if status.SampledAtMS != current.SampledAtMS {
		t.Fatalf("lost wall clock timestamp: %d", status.SampledAtMS)
	}
	wifi := status.WiFi[0]
	if status.CPUPercent == nil || *status.CPUPercent != 75 || wifi.RX == nil || *wifi.RX != 200 || wifi.TX != nil {
		t.Fatalf("expected CPU and RX deltas but no rate for a reset TX counter: %+v", status)
	}
	current.BootID = "restarted"
	status = aicoStatus(before, current)
	if status.CPUPercent != nil || status.WiFi[0].RX != nil {
		t.Fatal("reported deltas across a reboot")
	}
}

func TestResourcesHTTP(t *testing.T) {
	meminfo := filepath.Join(t.TempDir(), "meminfo")
	writeMeminfo := func(data string) {
		if err := os.WriteFile(meminfo, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMeminfo("MemTotal: 2048 kB\nMemAvailable: 1024 kB\nCmaTotal: 1024 kB\nCmaAllocated: 256 kB\nCmaFree: 0 kB\n")
	oldMeminfo := resourceMeminfoPath
	resourceMeminfoPath = meminfo
	t.Cleanup(func() { resourceMeminfoPath = oldMeminfo })
	percent, voltage := byte(75), uint16(3980)
	calls := 0
	s := &Server{
		bridge: NewPhoneBridge(newTestLogger()),
		mcuRequest: func(ctx context.Context, request mcu.Request) (mcu.Response, error) {
			calls++
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 700*time.Millisecond || request.Op != "get_battery" {
				t.Fatalf("unbounded or non-battery MCU request: %+v", request)
			}
			return mcu.Response{Status: "OK", Battery: &mcu.Battery{Percent: &percent, Millivolts: &voltage}}, nil
		},
	}
	handler := s.Handler()
	r := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	r.RemoteAddr = "192.168.1.50:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var snapshot resourceSnapshot
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &snapshot) != nil {
		t.Fatalf("snapshot response: %d %s", w.Code, w.Body.String())
	}
	if snapshot.Battery == nil || *snapshot.Battery.Percent != percent || *snapshot.Battery.Millivolts != voltage || snapshot.SampledAtMS <= 0 {
		t.Fatalf("snapshot missing readings: %+v", snapshot)
	}
	if snapshot.CMA == nil || snapshot.CMA.TotalBytes != 1024*1024 || snapshot.CMA.UsedBytes != 256*1024 {
		t.Fatalf("snapshot CMA = %+v", snapshot.CMA)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("snapshot headers: %v", w.Header())
	}
	before := calls
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/resources", nil))
	if w.Code != 405 || w.Header().Get("Allow") != "GET" || calls != before {
		t.Fatal("resource endpoint must reject mutations before touching MCU")
	}
	s.mcuRequest = func(context.Context, mcu.Request) (mcu.Response, error) {
		return mcu.Response{}, errors.New("MCU disconnected")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"battery":null`) || !strings.Contains(w.Body.String(), `"disks":`) {
		t.Fatalf("missing MCU must preserve other metrics: %s", w.Body.String())
	}
	writeMeminfo("MemTotal: 2048 kB\nMemAvailable: 1024 kB\n")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cma":null`) || !strings.Contains(w.Body.String(), `"memory":{`) {
		t.Fatalf("kernel without CMA must report cma as null: %s", w.Body.String())
	}
}
