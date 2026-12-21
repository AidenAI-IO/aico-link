package agent

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"
)

const toolAicoStatus = "aico_status"

type AicoStatusTool struct{}

func (AicoStatusTool) Name() string { return toolAicoStatus }

func (AicoStatusTool) Description() string {
	return "Read current Aico Link controller hardware status (not the connected phone or computer): storage, Wi-Fi IPs and traffic rates, battery, CPU, NPU, memory and CMA. Unavailable readings are null."
}

func (AicoStatusTool) ArgsSchema() map[string]any { return objectArgsSchema(nil) }

func (AicoStatusTool) Call(ctx context.Context, input string) (string, error) {
	if input = strings.TrimSpace(input); input != "" {
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(input), &args) != nil || args == nil || len(args) != 0 {
			return toolErrorResultString(ctx, CodeInvalidArguments, "aico_status takes no arguments; use {}"), nil
		}
	}

	// Unlike the polling Web UI, a single tool call needs its own baseline.
	before := readResourceCounters()
	if err := sleepWithContext(ctx, 250*time.Millisecond); err != nil {
		return "", err
	}
	current := readResourceSnapshot(ctx, nil)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data, err := json.Marshal(aicoStatus(before, current))
	return string(data), err
}

type aicoStatusResult struct {
	SampledAtMS int64          `json:"sampled_at_ms"`
	Battery     *statusBattery `json:"battery"`
	WiFi        []statusWiFi   `json:"wifi"`
	CPUPercent  *float64       `json:"cpu_percent"`
	NPUPercent  *float64       `json:"npu_percent"`
	Memory      *statusUsage   `json:"memory"`
	CMA         *statusUsage   `json:"cma"`
	Disks       []statusDisk   `json:"disks"`
}

type statusBattery struct {
	Percent     *byte   `json:"percent"`
	Millivolts  *uint16 `json:"millivolts"`
	ChargeState string  `json:"charge_state"`
}

type statusWiFi struct {
	Name string   `json:"name"`
	IPs  []string `json:"ips"`
	RX   *float64 `json:"rx_bytes_per_second"`
	TX   *float64 `json:"tx_bytes_per_second"`
}

type statusDisk struct {
	Path  string       `json:"path"`
	Usage *statusUsage `json:"usage"`
}

type statusUsage struct {
	resourceUsage
	FreeBytes   uint64  `json:"free_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

func aicoStatus(before, current resourceSnapshot) aicoStatusResult {
	result := aicoStatusResult{
		SampledAtMS: current.SampledAtMS,
		NPUPercent:  current.NPUPercent,
		Memory:      usageStatus(current.Memory),
		CMA:         usageStatus(current.CMA),
		Disks:       make([]statusDisk, 0, len(current.Disks)),
		WiFi:        make([]statusWiFi, 0, len(current.WiFi)),
	}
	if b := current.Battery; b != nil {
		result.Battery = &statusBattery{Percent: b.Percent, Millivolts: b.Millivolts, ChargeState: b.ChargeState}
	}
	for _, disk := range current.Disks {
		result.Disks = append(result.Disks, statusDisk{Path: disk.Path, Usage: usageStatus(disk.Usage)})
	}

	elapsed := current.SampledAtMS - before.SampledAtMS
	if before.BootID != current.BootID || elapsed <= 0 {
		before = resourceSnapshot{}
	}
	if a, b := before.CPU, current.CPU; a != nil && b != nil && b.Total > a.Total && b.Idle >= a.Idle {
		total, idle := b.Total-a.Total, b.Idle-a.Idle
		if idle <= total {
			result.CPUPercent = new(resourcePercent(total-idle, total))
		}
	}
	for _, iface := range current.WiFi {
		wifi := statusWiFi{Name: iface.Name, IPs: iface.IPs}
		for _, old := range before.WiFi {
			if old.Name == iface.Name && old.Index == iface.Index {
				wifi.RX = resourceByteRate(old.RXBytes, iface.RXBytes, elapsed)
				wifi.TX = resourceByteRate(old.TXBytes, iface.TXBytes, elapsed)
				break
			}
		}
		result.WiFi = append(result.WiFi, wifi)
	}
	return result
}

func resourceByteRate(before, current *uint64, elapsedMS int64) *float64 {
	if before == nil || current == nil || *current < *before || elapsedMS <= 0 {
		return nil
	}
	return new(math.Round(float64(*current-*before) * 1000 / float64(elapsedMS)))
}

func resourcePercent(used, total uint64) float64 {
	return math.Round(1000*float64(used)/float64(total)) / 10
}

func usageStatus(usage *resourceUsage) *statusUsage {
	if usage == nil || usage.TotalBytes == 0 || usage.UsedBytes > usage.TotalBytes {
		return nil
	}
	return &statusUsage{
		resourceUsage: *usage,
		FreeBytes:     usage.TotalBytes - usage.UsedBytes,
		UsedPercent:   resourcePercent(usage.UsedBytes, usage.TotalBytes),
	}
}
