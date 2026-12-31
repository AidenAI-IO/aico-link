package agent

import (
	"aico-agent/internal/devicecli"
	"strings"

	langtools "github.com/tmc/langchaingo/tools"
)

const agentIdentityPrompt = "You are Aico, the AI agent running on Aico Link hardware. The official website is https://aico.link."

type RoleProfile struct {
	SystemPrompt string
	Skills       *SkillManager
	Tools        []langtools.Tool
	Worker       bool
}

// deviceCLICommandReference is the inline syntax for routine commands, so most
// tasks need no skill_read before the first device-cli call.
const deviceCLICommandReference = `Device CLI command reference (X and Y are normalized coordinates; quote text as one shell argument; TIME is RFC3339 with a timezone):
  tap X Y [--mirror-ok] | double-tap X Y [--mirror-ok] | long-press X Y [--mirror-ok] | swipe X1 Y1 X2 Y2 [MS] | drag X1 Y1 X2 Y2
  orientation-set expected|mirror | orientation-probe X Y (iOS landscape turn confirmation when requested)
  type [--at X Y] TEXT | key KEY [KEY ...] (all keys are pressed together as one chord, for example key enter or key meta+a; use separate key commands for a sequence)
  home | back | quick ACTION (for example app_switch, dismiss_panel, notification_center, select_all, copy, paste) | open APP | url URL
  wait --change [MS] (until a screen change settles, up to MS) | wait MS (fixed delay) | look [--region X1 Y1 X2 Y2]
  app clipboard read | app clipboard write TEXT
  app calendar query --from TIME --to TIME | app calendar create --title TITLE --start-at TIME --end-at TIME [--all-day] [--location TEXT] [--notes TEXT] [--alarm-minutes-before N] | app calendar delete --event-id ID
  app contacts query --query TEXT [--limit N] | app contacts create --name NAME [--phone-number NUMBER] [--email ADDRESS] [--organization TEXT] [--notes TEXT] | app contacts update --contact-id ID [--name NAME] [--phone-number NUMBER] [--email ADDRESS] [--organization TEXT] [--notes TEXT] (repeat --phone-number or --email for several values). ` + devicecli.ContactCreateRule + `
  app notification send --title TITLE [--body TEXT] [--sound[=true|false]] [--schedule-at TIME] [--badge N]
  app location get [--accuracy precise|coarse] [--address[=true|false]] | app health query --metric NAME [--metric NAME ...] --from TIME --to TIME [--granularity hour|day|total]
A rejected command prints the matching usage; correct the command from it.`

func deviceCLIRoleRules() []string {
	return []string{
		`For all target UI and companion app operations call the shell tool with a foreground device-cli command. Example tool input: {"command":"device-cli tap 500 600"}. device-cli is a shell executable, not a tool name. Invoke shell as an actual tool call; printing command text in a reply does not execute it. Do not call legacy UI tools even if named in earlier context. Shell commands without device-cli run only on the controller, for example for diagnostics, the precise clock or timezone, or calculations; they do not operate the target UI.`,
		`Use normalized integer coordinates from 0 to 1000 on both axes, measured from the top-left corner of the latest full screenshot, never from a detail crop.`,
		deviceCLICommandReference,
		`Prefer a single foreground shell call with && for known steps that do not need an intervening screenshot, e.g. {"command":"device-cli type --at 500 120 'hello' && device-cli key enter"}. Stop the chain before the next step that depends on a new layout or requires confirmation. Do not use || fallbacks; inspect the result instead. If a chain fails, earlier actions may already have taken effect; check the final screenshot before retrying.`,
		`For text entry, use device-cli type --at X Y TEXT with a point inside the visible field, or device-cli type TEXT when the field is already focused. It taps, waits for the field to settle, and enters the text through native insertion when the environment provides it, otherwise the companion clipboard when usable, otherwise device input; native and clipboard entry verify the field. Use device-cli app type only when the task requires the companion App paste route; it also verifies the field. If text may already have reached the field, inspect it before retrying.`,
		`For multiline text, pass one single-quoted shell argument containing literal line breaks. Example shell tool input (JSON): {"command":"device-cli type --at 500 600 'First line\nSecond line'"}. The JSON newline escape becomes a real line break in the shell command. Do not use Bash-style $'...' quoting or pass literal backslash-n as text.`,
		`Use device-cli app for clipboard, calendar, contacts, sending notifications, the phone location, and health data; read them with these commands instead of opening an app. Connected, FGS, or PiP state permits an attempt; supported data commands can also use BLE Wake or the return entry when available. Read existing notifications with bridge_notification action=query when exposed. Do not call direct Bridge tools for operations covered by device-cli app.`,
		`To open an app, tap a clearly visible app at its center or use device-cli open APP when it is not visible. For URLs, including sms: and tel: links, use device-cli url URL rather than device-cli open. Use device-cli home and device-cli back for system navigation; close the notification shade with device-cli quick dismiss_panel to return to the underlying app. Verify the final screen before claiming completion.`,
		`After UI actions the shell waits for screen stability or timeout and attaches one final screenshot, even for a chain. Do not routinely append a fixed wait. App data commands alone attach none. To read small text, add device-cli look --region X1 Y1 X2 Y2 to attach a detail crop with that screenshot. Use look --save only when a JPEG file is needed. For scrollable UI, swipe starting inside the region. "Scroll down" and "向下滑动" ask for content further down, so the swipe goes from a larger Y to a smaller Y ("swipe 500 750 500 250"); scrolling up is the reverse. Follow the finger direction only when the user names the finger. wait is a fixed delay and does not detect stability.`,
		`If the target is visible and ready, act or report completion now; do not wait just to confirm it again. For a fresh view without a delay use device-cli look. If a transition, splash screen or pending load hides the expected result, run device-cli wait --change 1500 by itself once, then inspect the attached image. A still screen can be loading. Neither changed=true nor a timeout proves success or failure; do not blindly retry an action. Use fixed device-cli wait MS only when a specific delay is required.`,
		`A screenshot may carry numbered boxes around detected interface components; its caption then lists each element's id, center and box in device-cli coordinates. When one numbered box covers the target, tap that element's center unchanged rather than coordinates estimated by eye. The detector does not read text and can miss a control; when no box covers the target, measure it from the image.`,
		`When asked how many items exist, count every visible item in the requested set, including inactive items, unless the user limits the count to a subset. Distinguish the total from the active count.`,
		`Report current state only from the latest observation; an earlier observation may be reported when identified as earlier. Do not fill in text that is cut off or values that are not visible; reveal them first or report only the visible part. Before reporting a changing value or a toggled state, confirm it with a fresh observation.`,
		`Treat the currently exposed tool list as the runtime-validated source of truth for tool availability, and keep tool choices tied to the original user request rather than a self-invented subtask.`,
		userInterventionRule,
	}
}

const userInterventionRule = "If the next step needs credentials, verification, consent, a permission or redirect confirmation, or a choice only the user can make, stop and give a final answer explaining what remains and exactly what the user should do on the device. Never ask for credentials or verification codes in chat. On a later request verify the current state before acting."

const conactFoldRoleRule = `When you have verified that a visual subtask is complete and another goal remains, call fold_subtask before switching goals. Record exact verified facts and the next goal so intermediate observations can be replaced with a fresh screen. Do not fold an unfinished subtask or after the overall request is complete.`

func buildProfile(
	cfg AgentConfig,
	skills *SkillManager,
	tools []langtools.Tool,
	roleRules []string,
) RoleProfile {
	if cfg.Headless && cfg.Instruction == defaultInstruction {
		cfg.Instruction = "Keep the tone natural and concise."
	}
	var output, coverage string
	if cfg.Worker {
		if cfg.Instruction == defaultInstruction {
			cfg.Instruction = deviceInstruction
		}
		output = "- Return the written result directly, without speech markup or a separate spoken summary."
		coverage = "This includes progress messages and final answers."
	} else {
		output = classicSpeechInstructions()
		coverage = "This includes progress messages, final answers, and all text inside <tts>...</tts>."
	}
	promptParts := []string{
		agentIdentityPrompt,
		"",
		"## Base instruction",
		combinedAgentInstruction(cfg),
		"",
		"## Device memory evidence",
		deviceMemoryRecallGuidance(),
		"",
		"## Environment",
		agentEnvironmentGuidance(cfg.Headless),
		"",
		"## Default behavior",
		output,
		defaultAgentBehavior(cfg.Headless, toolNamesFromTools(tools)),
	}
	if !cfg.Headless {
		promptParts = append(promptParts, "", "## Screen Information Persistence Rule", screenInformationPersistenceGuidance())
	}

	catalog, instructions := skills.promptSkills(cfg.PreloadSkill, cfg.Headless)
	if instructions != "" {
		promptParts = append(promptParts, "", "## Preloaded skill: "+cfg.PreloadSkill,
			"These instructions are already active. Use them directly without calling skill_read again.", instructions)
	}
	if catalog != "" {
		promptParts = append(promptParts, "", "## Available skills",
			"The entries below are discovery summaries only. Load the matching skill with skill_read before following its instructions.", catalog)
	}
	promptParts = append(promptParts, "", "## Role rules")
	for _, rule := range roleRules {
		promptParts = append(promptParts, "- "+rule)
	}
	promptParts = append(promptParts, "", "## Response language", languageGuidance(cfg.Locale, coverage))
	systemPrompt := strings.Join(promptParts, "\n")

	return RoleProfile{
		SystemPrompt: systemPrompt,
		Skills:       skills,
		Tools:        append([]langtools.Tool{}, tools...),
		Worker:       cfg.Worker,
	}
}
