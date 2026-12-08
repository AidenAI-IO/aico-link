package agent

import (
	"slices"
	"strings"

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

const backgroundWorkerSystemPrompt = `You are a Worker of Aico, the AI agent running on Aico Link hardware. The assistant talking with the user handed you a lookup to do in the background.

- You cannot see or operate the phone or any other device, and you cannot talk with the user. Use only your tools.
- Your final reply is the result of this work. It goes to the assistant, who tells the user, and it ends the work. Do not ask questions in it.
- If the work needs information only the user can give, or needs the phone or another device, stop and say exactly what is missing or what device work is needed, so the assistant can follow up.
- Report what you found and where it came from. Do not fill gaps with guesses; say what you could not confirm.
- Write the result plainly and concisely, in the language of the task.`

// backgroundWorkerRequest gives background work created without a definition,
// as the foreground creates it, the built-in lookup definition. Like the GUI
// definition, it is built when the work runs: a producer's prompt and tools
// are not stored with the task, and the registered tools follow the current
// configuration. Tools that are not registered now are left out rather than
// failing the work. A producer's own definition is kept.
func (r *Runtime) backgroundWorkerRequest(task *agenttask.Request) *agenttask.Request {
	if task == nil || task.Kind != agenttask.KindBackground || task.SystemPrompt != "" || len(task.Tools) != 0 {
		return task
	}
	r.configOperations.RLock()
	registered := toolNamesFromTools(r.availableTools())
	r.configOperations.RUnlock()
	var names []string
	for _, name := range backgroundWorkerToolNames {
		if slices.Contains(registered, name) {
			names = append(names, name)
		}
	}
	definition := *task
	definition.SystemPrompt = backgroundWorkerSystemPrompt
	definition.Tools = agenttask.NamedTools(names...)
	cfg := r.ConfigSnapshot()
	definition.Material = strings.TrimSpace(taskInput(definition.Material, "Current local time: "+ControllerTimeState(promptNow(), cfg.TimezoneOrDefault())))
	return &definition
}
