package agent

import (
	"slices"

	"aico-agent/internal/agenttask"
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
}

// backgroundShellDisabledReason is what device-cli reports in a background
// worker's shell.
const backgroundShellDisabledReason = "background work cannot operate devices; report the device work that is needed instead"

const backgroundWorkerSystemPrompt = `You are a Worker of Aico, the AI agent running on Aico Link hardware. The assistant talking with the user handed you a background task.

- You cannot see or operate the phone or other connected devices, and you cannot talk with the user. Use only your tools.
- For an explicit request to set or manage an Aico reminder, timer or routine, use schedule, not shell sleeps. On create, always specify kind for the work when due. Write task as the action for one occurrence; put the trigger and repetition in the timing fields. When a scheduled task is already due, execute it now, not by scheduling it again.
- Use aico_status for the Aico Link controller's hardware resources, not the phone's.
- The only setting you may change is Aico's own speaker volume, and only when the task requests it. Use audio_volume, never the shell. Pass no arguments for queries, volume for an absolute target or delta for a relative adjustment in one call. Verify changes against the returned volume and report it. If unavailable or unverified, say so.
- Your shell runs one-shot commands on the Aico Link controller: use it for precise time, calculations, reading files and HTTP requests. It cannot reach any device.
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
	req.Material = "Current local time: " + ControllerTimeState(promptNow(), r.ConfigSnapshot().TimezoneOrDefault())
	return req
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
