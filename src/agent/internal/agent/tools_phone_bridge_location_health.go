package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	locationBridgeTimeout = 20 * time.Second
	healthBridgeTimeout   = 20 * time.Second
)

// healthMetrics are the read-only metrics the Aico App reports from HealthKit
// (iOS) and Health Connect (Android).
var healthMetrics = []string{
	"steps", "distance", "active_energy", "heart_rate",
	"resting_heart_rate", "sleep", "body_mass", "workouts",
}

// LocationTool reads the connected phone's current location.
type LocationTool struct {
	bridge   *PhoneBridge
	restorer *PhoneBridgeRestorer
}

func NewLocationTool(bridge *PhoneBridge, restorer *PhoneBridgeRestorer) *LocationTool {
	return &LocationTool{bridge: bridge, restorer: restorer}
}

func (t *LocationTool) Name() string { return toolBridgeLocation }

func (t *LocationTool) Description() string {
	return `Read the connected phone's current location (one fix) via the phone bridge. ` +
		`Returns latitude, longitude, accuracy_m, captured_at, age_seconds, precise and, unless include_address is false, an address resolved on the phone (name, street, district, city, region, country, formatted). ` +
		`With "cached": true the result is the district-level area recorded when Aico App was last open (see age_seconds and note): name only the district or city and say it may be out of date. ` +
		`Use it only when the request depends on where the user is now, such as places nearby, directions, local weather, or "where am I"; request accuracy "coarse" when the city or district is enough. ` +
		`The location is personal: use it for the current request and do not save it to memory unless the user asks.`
}

func (t *LocationTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"action":          stringEnumArgSchema("Optional; the only action is get.", "get"),
		"accuracy":        stringEnumArgSchema("precise (default, street level) or coarse (about 1 km).", "precise", "coarse"),
		"include_address": boolArgSchema("Resolve the fix to an address on the phone. Defaults to true."),
	})
}

type locationArgs struct {
	Action         string `json:"action"`
	Accuracy       string `json:"accuracy"`
	IncludeAddress *bool  `json:"include_address"`
}

func (t *LocationTool) Call(ctx context.Context, input string) (string, error) {
	var args locationArgs
	if trimmed := strings.TrimSpace(input); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			te := NewToolError(CodeInvalidArguments, fmt.Sprintf("invalid input: %v. Expected JSON like {} or {\"accuracy\":\"coarse\"}", err))
			SetToolError(ctx, te)
			return toolErrorString(te), nil
		}
	}
	if action := strings.ToLower(strings.TrimSpace(args.Action)); action != "" && action != "get" {
		te := NewToolError(CodeInvalidArguments, fmt.Sprintf("unknown action %q, the only action is \"get\"", args.Action))
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	accuracy := strings.ToLower(strings.TrimSpace(args.Accuracy))
	switch accuracy {
	case "":
		accuracy = "precise"
	case "precise", "coarse":
	default:
		te := NewToolError(CodeInvalidArguments, fmt.Sprintf("unknown accuracy %q, expected \"precise\" or \"coarse\"", args.Accuracy))
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	includeAddress := true
	if args.IncludeAddress != nil {
		includeAddress = *args.IncludeAddress
	}
	payload, _ := json.Marshal(map[string]any{
		"accuracy":        accuracy,
		"include_address": includeAddress,
	})
	return sendBridgeDataCommand(ctx, t.bridge, t.restorer, BridgeCommand{
		ID:        nextBridgeCmdID("location_get"),
		Type:      "location_get",
		Payload:   payload,
		TimeoutMs: int(locationBridgeTimeout / time.Millisecond),
	})
}

// HealthTool reads aggregated health data from the connected phone.
type HealthTool struct {
	bridge   *PhoneBridge
	restorer *PhoneBridgeRestorer
}

func NewHealthTool(bridge *PhoneBridge, restorer *PhoneBridgeRestorer) *HealthTool {
	return &HealthTool{bridge: bridge, restorer: restorer}
}

func (t *HealthTool) Name() string { return toolBridgeHealth }

func (t *HealthTool) Description() string {
	return `Read health data from the connected phone (Apple Health on iOS, Health Connect on Android) via the phone bridge. Read-only. ` +
		`Times are RFC3339 with timezone; use the connected phone environment timezone when available. ` +
		`granularity "day" (default, up to 92 days) or "hour" (up to 7 days) returns a total plus per-bucket values; "total" returns one value for up to 366 days. ` +
		`Units: steps count, distance m, active_energy kcal, heart_rate and resting_heart_rate bpm (avg, and min/max for heart_rate), sleep minutes per night keyed by wake-up date, body_mass kg samples, workouts as a list. ` +
		`A metric listed under unavailable was not allowed by the user. On iOS a metric with no data may also mean the user did not allow it; say so instead of claiming they recorded nothing. ` +
		`If the phone is locked the read fails; ask the user to unlock it and retry. Health data is personal: answer the request and do not save it to memory unless the user asks.`
}

func (t *HealthTool) ArgsSchema() map[string]any {
	metrics := stringArrayArgSchema("Metrics to read.", []string{"steps"}, []string{"sleep", "heart_rate"})
	metrics["items"] = stringEnumArgSchema("", healthMetrics...)
	metrics["minItems"] = 1
	return objectArgsSchema(map[string]any{
		"action":      stringEnumArgSchema("Optional; the only action is query.", "query"),
		"metrics":     metrics,
		"from":        stringArgSchema("Range start as RFC3339 with timezone.", "2026-07-10T00:00:00+08:00"),
		"to":          stringArgSchema("Range end as RFC3339 with timezone.", "2026-07-11T00:00:00+08:00"),
		"granularity": stringEnumArgSchema("Bucket size for steps, distance, energy and heart rate. Defaults to day.", "hour", "day", "total"),
	}, "metrics", "from", "to")
}

type healthArgs struct {
	Action      string   `json:"action"`
	Metrics     []string `json:"metrics"`
	From        string   `json:"from"`
	To          string   `json:"to"`
	Granularity string   `json:"granularity"`
}

// healthRangeLimits mirror the Aico App's checks so a bad range fails here
// instead of after a phone round trip.
var healthRangeLimits = map[string]time.Duration{
	"hour":  7 * 24 * time.Hour,
	"day":   92 * 24 * time.Hour,
	"total": 366 * 24 * time.Hour,
}

func (t *HealthTool) Call(ctx context.Context, input string) (string, error) {
	invalid := func(message string) (string, error) {
		te := NewToolError(CodeInvalidArguments, message)
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	var args healthArgs
	if err := json.Unmarshal([]byte(strings.TrimSpace(input)), &args); err != nil {
		return invalid(fmt.Sprintf("invalid input: %v. Expected JSON like {\"metrics\":[\"steps\"],\"from\":\"2026-07-10T00:00:00+08:00\",\"to\":\"2026-07-11T00:00:00+08:00\"}", err))
	}

	if action := strings.ToLower(strings.TrimSpace(args.Action)); action != "" && action != "query" {
		return invalid(fmt.Sprintf("unknown action %q, the only action is \"query\"", args.Action))
	}

	metrics := make([]string, 0, len(args.Metrics))
	seen := map[string]bool{}
	for _, raw := range args.Metrics {
		metric := strings.ToLower(strings.TrimSpace(raw))
		if metric == "" || seen[metric] {
			continue
		}
		if !slices.Contains(healthMetrics, metric) {
			return invalid(fmt.Sprintf("unknown metric %q, expected any of: %s", raw, strings.Join(healthMetrics, ", ")))
		}
		seen[metric] = true
		metrics = append(metrics, metric)
	}
	if len(metrics) == 0 {
		return invalid("metrics must list at least one of: " + strings.Join(healthMetrics, ", "))
	}

	from, errFrom := time.Parse(time.RFC3339, strings.TrimSpace(args.From))
	to, errTo := time.Parse(time.RFC3339, strings.TrimSpace(args.To))
	if errFrom != nil || errTo != nil {
		return invalid("from and to must be RFC3339 times with timezone")
	}
	if !to.After(from) {
		return invalid("to must be after from")
	}
	granularity := strings.ToLower(strings.TrimSpace(args.Granularity))
	if granularity == "" {
		granularity = "day"
	}
	limit, ok := healthRangeLimits[granularity]
	if !ok {
		return invalid(fmt.Sprintf("unknown granularity %q, expected \"hour\", \"day\", or \"total\"", args.Granularity))
	}
	if to.Sub(from) > limit {
		return invalid(fmt.Sprintf("%s granularity covers at most %d days; use a coarser granularity or a shorter range", granularity, int(limit.Hours()/24)))
	}

	payload, _ := json.Marshal(map[string]any{
		"metrics":     metrics,
		"from":        strings.TrimSpace(args.From),
		"to":          strings.TrimSpace(args.To),
		"granularity": granularity,
	})
	return sendBridgeDataCommand(ctx, t.bridge, t.restorer, BridgeCommand{
		ID:        nextBridgeCmdID("health_query"),
		Type:      "health_query",
		Payload:   payload,
		TimeoutMs: int(healthBridgeTimeout / time.Millisecond),
	})
}

// sendBridgeDataCommand sends a read command and returns the app's data object
// with ok:true, or the app's structured error.
func sendBridgeDataCommand(ctx context.Context, bridge *PhoneBridge, restorer *PhoneBridgeRestorer, cmd BridgeCommand) (string, error) {
	resp, restored, err := sendRoutedBridgeCommand(ctx, bridge, restorer, cmd)
	if err != nil {
		te := NewToolError(CodeBridgeNotConnected, err.Error())
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	if resp.Error != nil {
		SetToolError(ctx, resp.Error)
		return toolErrorString(resp.Error), nil
	}
	// A read that succeeds must carry data; ok alone would let the model
	// report a location or health value it never received.
	if len(resp.Data) == 0 {
		te := NewToolError(CodeToolExecutionFailed, cmd.Type+" returned no data")
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	var result map[string]any
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		te := NewToolError(CodeToolExecutionFailed, fmt.Sprintf("decode %s data: %v", cmd.Type, err))
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	// JSON null decodes to a nil map without an error.
	if result == nil {
		te := NewToolError(CodeToolExecutionFailed, cmd.Type+" returned null data")
		SetToolError(ctx, te)
		return toolErrorString(te), nil
	}
	result["ok"] = true
	if restored {
		result["restored_from_return_entry"] = true
	}
	return jsonString(result), nil
}
