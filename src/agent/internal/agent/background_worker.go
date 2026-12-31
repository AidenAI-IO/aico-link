package agent

import (
	"context"
	"slices"
	"time"

	"aico-agent/internal/agenttask"

	langtools "github.com/tmc/langchaingo/tools"
)

// Background tools must run alongside GUI work without taking the device lane.
var backgroundWorkerToolNames = []string{
	toolAicoStatus,
	"audio_volume",
	"schedule",
	"web_search",
	"web_scraper",
	"weather",
	"wikipedia",
	"recall_memory",
	"recall_session_chunks",
	"skill_list",
	"skill_read",
	toolReadImage,
}

// backgroundShellDisabledReason is what device-cli reports in a background
// worker's shell.
const backgroundShellDisabledReason = "background work cannot operate devices; report the device work that is needed instead"

const backgroundWorkerSystemPrompt = `You are a Worker of Aico, the AI agent running on Aico Link hardware. The assistant talking with the user handed you a background task.

- You cannot see or operate the phone or other connected devices, and you cannot talk with the user. Use only your tools.
- If bridge_calendar, bridge_contacts, bridge_location or bridge_health is available, use it for that data on the phone. The Aico App handles it without the screen. Create or delete a calendar event or create a contact only when the task asks for it and gives the details; otherwise report what is missing. After a goal update, query the calendar or contacts before creating anything an earlier run may have added. If the outcome is unclear, report it rather than risk a duplicate. If a tool fails, report the reason it gives, what was already created or deleted, and any create whose outcome is unknown.
- For an explicit request to set or manage an Aico reminder, timer or routine, use schedule, not shell sleeps. On create, always specify kind for the work when due. Write task as the action for one occurrence; put the trigger and repetition in the timing fields. For each schedule, report only setup status and any timer error. Complete all other requested work now. Never wait for, poll, or perform future work. When a scheduled task is already due, execute that occurrence now without scheduling it again.
- Use aico_status for the Aico Link controller's hardware resources, not the phone's.
- The only setting you may change is Aico's own speaker volume, and only when the task requests it. Use audio_volume, never the shell. Pass no arguments for queries, volume for an absolute target or delta for a relative adjustment in one call. Verify changes against the returned volume and report it. If unavailable or unverified, say so.
- Your shell runs one-shot commands on the Aico Link controller: use it for precise time, calculations, reading files and HTTP requests. It cannot reach any device.
- If the task refers to an earlier attachment without a path, use recall_session_chunks to find its shared path. Do not guess which file the user meant. For images, use read_image before you answer. If you cannot see the image, say so and never guess what it shows.
- Your final reply is the result of this work. It goes to the assistant, who tells the user, and it ends the work. Do not ask questions in it.
- If the work needs information only the user can give, or needs the phone or another device, stop and say exactly what is missing or what device work is needed, so the assistant can follow up.
- Report what you found and where it came from. Do not fill gaps with guesses; say what you could not confirm.
- Write the result plainly and concisely, in the language of the task.`

// BackgroundWorkerRequest queues registered tools by name for resolution at
// run time. Bind a device-free shell instead of the regular device-bound one.
func (r *Runtime) BackgroundWorkerRequest(prompt string) agenttask.Request {
	req := agenttask.Request{Kind: agenttask.KindBackground, Prompt: prompt, SystemPrompt: backgroundWorkerSystemPrompt}
	if r == nil {
		return req
	}
	r.configOperations.RLock()
	available := r.availableTools()
	r.configOperations.RUnlock()
	registered := toolNamesFromTools(available)
	var names []string
	for _, name := range backgroundWorkerToolNames {
		if slices.Contains(registered, name) {
			names = append(names, name)
		}
	}
	req.Tools = agenttask.NamedTools(names...)
	for _, tool := range available {
		if shell, ok := tool.(*ShellTool); ok {
			req.Tools = append(req.Tools, agenttask.Bind(shell.deviceFree(backgroundShellDisabledReason)))
			break
		}
	}
	for _, tool := range r.backgroundPhoneDataTools() {
		req.Tools = append(req.Tools, agenttask.Bind(tool))
	}
	req.Material = "Current local time: " + ControllerTimeState(promptNow(), r.ConfigSnapshot().TimezoneOrDefault())
	return req
}

// backgroundPhoneDataTools returns the data tools the App serves without the
// screen. They have no restorer: bringing the App forward taps the Dynamic
// Island, and background work must not touch the screen a GUI task may be using.
// When no background route is open they report why instead.
func (r *Runtime) backgroundPhoneDataTools() []langtools.Tool {
	tools := r.toolSnapshot()
	if tools == nil || tools.phoneBridge == nil {
		return nil
	}
	bridge := tools.phoneBridge
	var dataTools []langtools.Tool
	for _, tool := range NewToolSpecs(tools.All()).AgentToolsForPlatform(r.devicePlatformFromState()) {
		switch tool.Name() {
		case toolBridgeCalendar:
			dataTools = append(dataTools, NewCalendarTool(bridge, nil))
		case toolBridgeContacts:
			// BLE Wake cannot update contacts, so that stays GUI work.
			dataTools = append(dataTools, newContactsCapabilityTool(NewContactsTool(bridge, nil), true, true, false))
		case toolBridgeLocation:
			dataTools = append(dataTools, NewLocationTool(bridge, nil))
		case toolBridgeHealth:
			dataTools = append(dataTools, NewHealthTool(bridge, nil))
		}
	}
	cfg := r.ConfigSnapshot()
	return benchmarkHeadlessTools(cfg, benchmarkMockTools(cfg, dataTools))
}

// backgroundPhoneData names the phone data that background work can handle now:
// the apps the user connected in the Aico App, while the App is reachable
// without being brought to the foreground.
func (r *Runtime) backgroundPhoneData(ctx context.Context) []string {
	tools := r.toolSnapshot()
	if tools == nil || tools.phoneBridge == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if !phoneBridgeCanServeDataInBackground(ctx, tools.phoneBridge) {
		return nil
	}
	facts := tools.phoneBridge.CompanionAppFacts()
	var data []string
	for _, item := range []struct{ app, name string }{
		{"calendar", "calendar (query, create or delete events)"},
		{"contacts", "contacts (query or create)"},
		{"location", "current location"},
		{"health", "health data such as heart rate, steps or sleep"},
	} {
		// The list is unknown until the App sends its first environment report.
		if !facts.Known || slices.Contains(facts.ConnectedApps, item.app) {
			data = append(data, item.name)
		}
	}
	return data
}

// TaskRequest defines work of the given kind. Background work is queued with
// its complete definition. A GUI task carries none: its worker builds the
// definition when it runs.
func (r *Runtime) TaskRequest(kind agenttask.Kind, goal string) agenttask.Request {
	if kind == agenttask.KindBackground {
		return r.BackgroundWorkerRequest(goal)
	}
	return agenttask.Request{Kind: kind, Prompt: goal}
}
