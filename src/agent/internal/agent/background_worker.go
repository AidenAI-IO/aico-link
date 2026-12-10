package agent

import (
	"slices"

	"aico-agent/internal/agenttask"
)

// backgroundWorkerToolNames are the runtime tools of background work the
// foreground creates: lookups and read-only recall. None touches a device, so
// the work never waits for the device lane and runs alongside GUI work. None
// asks the user to act: a background conversation is in memory and does not
// survive a pause.
var backgroundWorkerToolNames = []string{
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

const backgroundWorkerSystemPrompt = `You are a Worker of Aico, the AI agent running on Aico Link hardware. The assistant talking with the user handed you a lookup to do in the background.

- You cannot see or operate the phone or any other device, and you cannot talk with the user. Use only your tools.
- Your shell runs one-shot commands on the Aico Link controller: use it for precise time, calculations, reading files and HTTP requests. It cannot reach any device.
- Your final reply is the result of this work. It goes to the assistant, who tells the user, and it ends the work. Do not ask questions in it.
- If the work needs information only the user can give, or needs the phone or another device, stop and say exactly what is missing or what device work is needed, so the assistant can follow up.
- Report what you found and where it came from. Do not fill gaps with guesses; say what you could not confirm.
- Write the result plainly and concisely, in the language of the task.`

// BackgroundWorkerRequest assembles the complete definition of background
// lookup work the foreground submits: the lookup system prompt, the lookup
// tools registered now, and the current local time as task material. Lookup
// tools are named, so the queued task resolves their implementations when it
// runs. The shell is bound instead: a device-free copy of the registered
// shell, which a bound tool keeps off the device lane, so background work
// runs alongside GUI work.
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
