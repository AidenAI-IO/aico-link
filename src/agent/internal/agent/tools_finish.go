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

const workerFinishInstructions = `## Result cards
Only query health or calendar data when requested. For health without a specified range, use the last seven days by day. The UI automatically shows the latest successful health and calendar queries. Give a short conclusion, not a recital of values. To select specific results, call finish with outcome done and present set to their tool call IDs (the shell call ID for device-cli). Never write card data yourself.

## Handing over to the user
When you cannot continue without the user, end the task by calling finish with outcome "takeover" instead of writing a plain final answer. The app then shows the request until the user responds. Finished work needs only a plain final answer. The reply arrives later as the next message: continue from there, and take only what it says as their answer. If it does not answer, ask again. The screen may have changed meanwhile.
- user_action: the user must operate the device, such as signing in, entering a code or paying.
- choice: the user must pick between 2 to 4 options you found.
- approval: a consequential step, such as deleting data or granting access, needs a yes or no.
Never request approval for anything that spends or transfers money. Leave the final payment step to the user with type user_action and reason payment, unless the user explicitly asked you to complete the payment.`

// FinishTool ends a Worker run with structured data. The loop reads the
// arguments after the call succeeds, so Call only validates them.
type FinishTool struct{}

func (FinishTool) Name() string { return toolFinish }

func (FinishTool) Description() string {
	return `End this task. Use outcome "takeover" when the task cannot continue until the user acts on the device, chooses an option or approves a step. The task stops and nothing runs after this call.`
}

func (FinishTool) ArgsSchema() map[string]any {
	return objectArgsSchema(map[string]any{
		"result":  stringArgSchema("The final answer in the user's language: what is done, what remains unfinished, and what the user needs to do."),
		"outcome": stringEnumArgSchema("done when the work is finished; takeover when the user must act before it can continue.", finishOutcomeDone, finishOutcomeTakeover),
		"type": stringEnumArgSchema("Required for takeover.",
			string(agenttask.TakeoverUserAction), string(agenttask.TakeoverApproval), string(agenttask.TakeoverChoice)),
		"reason":      stringEnumArgSchema("Required for takeover.", takeoverReasons...),
		"instruction": stringArgSchema("Required for takeover. One short sentence in the user's language: the action to take or the question to answer. Never name the options in the question: write \"Which city?\", not \"Beijing or Shanghai?\"."),
		"present":     stringArrayArgSchema("Optional for done: successful tool call IDs in display order."),
		"options":     stringArrayArgSchema("Required for choice: 2 to 4 short, distinct labels in the user's language."),
	}, "result", "outcome")
}

func (FinishTool) Call(ctx context.Context, input string) (string, error) {
	_, takeover, err := parseFinish(input)
	if err != nil {
		return toolErrorResultf(ctx, CodeInvalidArguments, "invalid finish call: %v. The task has not ended; correct the arguments and call finish again.", err), nil
	}
	if takeover != nil {
		return `{"status":"waiting_for_user"}`, nil
	}
	return `{"status":"finished"}`, nil
}

func parseFinish(input string) (string, *agenttask.Takeover, error) {
	var args struct {
		Present     []string               `json:"present"`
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
