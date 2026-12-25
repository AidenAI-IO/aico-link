package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"aico-agent/internal/agenttask"
	langtools "github.com/tmc/langchaingo/tools"
)

const (
	toolFinish = "finish"

	finishOutcomeDone     = "done"
	finishOutcomeTakeover = "takeover"
	takeoverReasonPayment = "payment"

	minTakeoverOptions          = 2
	maxTakeoverOptions          = 4
	maxTakeoverOptionRunes      = 40
	maxTakeoverInstructionRunes = 200
)

var takeoverReasons = []string{
	"authentication", "login_method_selection", "captcha", "verification_code",
	takeoverReasonPayment, "sensitive_operation", "redirect_confirmation", "permission_confirmation",
	"black_screen", "ambiguous_situation", "unsupported_action", "stuck", "other",
}

const workerFinishInstructions = `## Result previews
To show files in the app, save them in /share, then call finish with outcome done, preview_files listing them, and result containing only a short conclusion and a reminder to see details in the app.
- Reports, charts and documents: one file. Use dataviz where appropriate. HTML must be self-contained and static (inline SVG and CSS, no scripts, links or network). Identify the data source inside it.
- Pictures, whether found online, generated or captured: up to 9, in the order to show them. Save only the ones worth showing, in /share/images, as JPEG, PNG, WebP or GIF of at most 5 MB each; for a larger one, get a smaller version. For a picture from the web, set source to the page it came from.
- Audio, video, PDF or any other file: one file.
Never save health or location data to files. Use phone queries directly for these; choose hourly or daily buckets for trends. Calendar and health previews come automatically from tool data.

## Handing over to the user
When you cannot continue without the user, end the task by calling finish with outcome "takeover" instead of writing a plain final answer. The app then shows the request until the user responds. Other finished work needs only a plain final answer. The reply arrives later as the next message: continue from there, and take only what it says as their answer. If it does not answer, ask again. The screen may have changed meanwhile.
- user_action: the user must operate the device, such as signing in, entering a code or paying.
- choice: the user must pick between 2 to 4 options you found.
- approval: a consequential step, such as deleting data or granting access, needs a yes or no.
Never request approval for anything that spends or transfers money. Leave the final payment step to the user with type user_action and reason payment, unless the user explicitly asked you to complete the payment.`

// FinishTool ends a Worker run with structured data. The loop reads the
// arguments after the call succeeds. File metadata is resolved here, not by the model.
type FinishTool struct{}

func (FinishTool) Name() string { return toolFinish }

func (FinishTool) Description() string {
	return `End this task. Use outcome "takeover" when the task cannot continue until the user acts on the device, chooses an option or approves a step. The task stops and nothing runs after this call.`
}

func (FinishTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"preview_files": map[string]any{
			"type":        "array",
			"description": "Optional, for done only. Existing /share files to show in the app: one file of any type, or up to 9 pictures.",
			"items": objectArgsSchema(map[string]any{
				"path":   stringArgSchema("Absolute path inside /share."),
				"source": stringArgSchema("For a picture from the web, the http(s) address of the page it came from."),
			}, "path"),
		},
		"result":  stringArgSchema("The final answer in the user's language: what is done, what remains unfinished, and what the user needs to do."),
		"outcome": stringEnumArgSchema("done when the work is finished; takeover when the user must act before it can continue.", finishOutcomeDone, finishOutcomeTakeover),
		"type": stringEnumArgSchema("Required for takeover.",
			string(agenttask.TakeoverUserAction), string(agenttask.TakeoverApproval), string(agenttask.TakeoverChoice)),
		"reason":      stringEnumArgSchema("Required for takeover.", takeoverReasons...),
		"instruction": stringArgSchema("Required for takeover. One short sentence in the user's language: the action to take or the question to answer. Never name the options in the question: write \"Which city?\", not \"Beijing or Shanghai?\"."),
		"options":     stringArrayArgSchema("Required for choice: 2 to 4 short, distinct labels in the user's language."),
	}, "result", "outcome")
}

func (FinishTool) Call(ctx context.Context, input string) (string, error) {
	_, takeover, err := parseFinish(input)
	if err != nil {
		return toolErrorResultf(ctx, CodeInvalidArguments, "invalid finish call: %v. The task has not ended; correct the arguments and call finish again.", err), nil
	}
	if err := recordFinishPreview(ctx, input, takeover != nil); err != nil {
		return toolErrorResultf(ctx, CodeInvalidArguments, "%v", err), nil
	}
	if takeover != nil {
		return `{"status":"waiting_for_user"}`, nil
	}
	return `{"status":"finished"}`, nil
}

func parseFinish(input string) (string, *agenttask.Takeover, error) {
	var args struct {
		Result      string                 `json:"result"`
		Outcome     string                 `json:"outcome"`
		Type        agenttask.TakeoverType `json:"type"`
		Reason      string                 `json:"reason"`
		Instruction string                 `json:"instruction"`
		Options     []string               `json:"options"`
	}
	if err := json.Unmarshal([]byte(input), &args); err != nil {
		return "", nil, err
	}
	result := strings.TrimSpace(args.Result)
	if result == "" {
		return "", nil, errors.New("result is required")
	}
	switch args.Outcome {
	case finishOutcomeDone:
		return result, nil, nil
	case finishOutcomeTakeover:
	default:
		return "", nil, fmt.Errorf("unknown outcome %q", args.Outcome)
	}
	takeover := &agenttask.Takeover{Type: args.Type, Reason: args.Reason, Instruction: strings.TrimSpace(args.Instruction)}
	if !slices.Contains(takeoverReasons, takeover.Reason) {
		return "", nil, fmt.Errorf("unknown reason %q", takeover.Reason)
	}
	if n := len([]rune(takeover.Instruction)); n == 0 || n > maxTakeoverInstructionRunes {
		return "", nil, fmt.Errorf("instruction must have 1 to %d characters", maxTakeoverInstructionRunes)
	}
	if takeover.Reason == takeoverReasonPayment && takeover.Type != agenttask.TakeoverUserAction {
		return "", nil, errors.New("payments must use type user_action, so the user completes them on the device")
	}
	switch takeover.Type {
	case agenttask.TakeoverUserAction, agenttask.TakeoverApproval:
		return result, takeover, nil
	case agenttask.TakeoverChoice:
	default:
		return "", nil, fmt.Errorf("unknown type %q", takeover.Type)
	}
	if len(args.Options) < minTakeoverOptions || len(args.Options) > maxTakeoverOptions {
		return "", nil, fmt.Errorf("choice needs %d to %d options", minTakeoverOptions, maxTakeoverOptions)
	}
	seen := make(map[string]bool, len(args.Options))
	for i, label := range args.Options {
		label = strings.TrimSpace(label)
		if label == "" || seen[label] || len([]rune(label)) > maxTakeoverOptionRunes {
			return "", nil, fmt.Errorf("options must be distinct, with 1 to %d characters each", maxTakeoverOptionRunes)
		}
		seen[label] = true
		takeover.Options = append(takeover.Options, agenttask.TakeoverOption{ID: strconv.Itoa(i + 1), Label: label})
	}
	return result, takeover, nil
}

// withFinishTool adds finish to a visible Worker run by the task manager.
// Other runs have nowhere to publish a takeover and keep plain answers.
func withFinishTool(ctx context.Context, systemPrompt string, tools []langtools.Tool) (string, []langtools.Tool) {
	if agenttask.TakeoverRecorderFromContext(ctx) == nil {
		return systemPrompt, tools
	}
	return systemPrompt + "\n\n" + workerFinishInstructions, append(slices.Clone(tools), FinishTool{})
}
