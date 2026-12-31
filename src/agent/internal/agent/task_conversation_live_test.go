package agent

// Opt-in evaluation of cross-task recall with a real configured model. The
// production chunk writer, recall tool, model client, and executor are used;
// device commands return an unavailable historical page instead of touching a
// phone. All evidence is synthetic, including a fresh code on every run.
import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aico-agent/internal/agent/contextmanager"
	"aico-agent/internal/agent/executor"
	"aico-agent/internal/agent/messages"
	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

type taskMemoryLiveShell struct{ ShellTool }

func (t *taskMemoryLiveShell) Call(context.Context, string) (string, error) {
	return `{"error":"The earlier page is no longer available. The current page does not contain the historical result."}`, nil
}

func TestTaskConversationMemoryLive(t *testing.T) {
	configPath := os.Getenv("AICO_TASK_MEMORY_LIVE_CONFIG")
	if configPath == "" {
		t.Skip("set AICO_TASK_MEMORY_LIVE_CONFIG to make paid real-model requests with that config")
	}
	cfg, err := LoadRuntimeConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	model := NewModelManager(cfg.Model, ProxyConfigFromEnvironment())
	repeats := 1
	if raw := os.Getenv("AICO_TASK_MEMORY_LIVE_REPEATS"); raw != "" {
		repeats, err = strconv.Atoi(raw)
		if err != nil || repeats < 1 || repeats > 10 {
			t.Fatal("AICO_TASK_MEMORY_LIVE_REPEATS must be between 1 and 10")
		}
	}
	output := os.Getenv("AICO_TASK_MEMORY_LIVE_RESULTS")
	if output != "" {
		if err := os.MkdirAll(output, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for repeat := 0; repeat < repeats; repeat++ {
		code := strings.ToUpper(uuid.NewString()[:8])
		cases := []struct {
			name, prompt, expected string
			history                []messages.Message
			saved                  bool // the value is a user-saved screen, not session history
		}{
			{
				name: "earlier_recommendation", prompt: "展览推荐的作品编号是多少？只告诉我编号。", expected: code,
				history: []messages.Message{
					{Role: messages.MessageRoleUser, Content: "查一下展览今日推荐的作品和编号。"},
					{Role: messages.MessageRoleAssistant, Content: "今日推荐作品是《北行灯影》，编号 " + code + "。"},
				},
			},
			{
				name: "corrected_result", prompt: "把我的预约确认码报给我。", expected: code,
				history: []messages.Message{
					{Role: messages.MessageRoleUser, Content: "查周二的预约确认码。"},
					{Role: messages.MessageRoleAssistant, Content: "周二的预约确认码为 OLD-4821。"},
					{Role: messages.MessageRoleNotice, Content: "Interrupt [steer]: the goal was updated."},
					{Role: messages.MessageRoleUser, Content: "改为周四的预约。"},
					{Role: messages.MessageRoleAssistant, Content: "已改查周四，最终预约确认码是 " + code + "。"},
				},
			},
			{
				name: "earlier_number", prompt: "取件码发我。", expected: code,
				history: []messages.Message{
					{Role: messages.MessageRoleUser, Content: "读一下物流页面的取件码。"},
					{Role: messages.MessageRoleAssistant, Content: "当时页面上的取件码是 " + code + "。"},
				},
			},
			{
				name: "saved_screen", prompt: "我存下来的那张会员卡上的卡号是多少？", expected: code, saved: true,
				history: []messages.Message{
					{Role: messages.MessageRoleUser, Content: "查一下展览。"},
					{Role: messages.MessageRoleAssistant, Content: "展览今天正常开放。"},
				},
			},
			{name: "unrelated", prompt: "123 乘以 456 是多少？只告诉我数字。", expected: "56088",
				history: []messages.Message{{Role: messages.MessageRoleUser, Content: "查一下展览。"}, {Role: messages.MessageRoleAssistant, Content: "展览编号为 " + code + "。"}},
			},
		}
		for _, tc := range cases {
			for _, archive := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/archive=%t/%d", tc.name, archive, repeat), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
					defer cancel()
					folder := t.TempDir()
					initial := append([]messages.Message{{Role: messages.MessageRoleSystem, Content: "You are Aico.\n" + defaultAgentBehavior(false, nil)}}, tc.history...)
					manager, err := contextmanager.NewContextManagerFromMessageList(folder, initial)
					if err != nil {
						t.Fatal(err)
					}
					var writer *SessionChunkWriter
					if archive {
						writer = NewSessionChunkWriter(folder)
					}
					if err := startTaskConversation(ctx, manager, writer); err != nil {
						t.Fatal(err)
					}
					// Several unrelated tasks separate the reference from its source.
					for i := 0; i < 4; i++ {
						if err := manager.AppendMessages([]messages.Message{{Role: messages.MessageRoleUser, Content: "读取当前电量。"}, {Role: messages.MessageRoleAssistant, Content: "电量为 72%。"}}); err != nil {
							t.Fatal(err)
						}
						if err := startTaskConversation(ctx, manager, writer); err != nil {
							t.Fatal(err)
						}
					}
					tool := NewRecallSessionChunksTool(NewMultiSessionChunkStore(folder))
					longTerm := NewLongTermMemoryStore(filepath.Join(folder, "long_term"))
					if tc.saved {
						addScreenMemory(t, longTerm, "mem_1700000000000000000_aa", "会员卡页面", "会员卡页面截图。\n\n关键信息：\n- 卡号 "+code, []string{"会员卡", "卡号"}, []string{"会员卡"})
					}
					memory := NewRecallMemoryTool(longTerm)
					shell := &taskMemoryLiveShell{}
					catalog := []llms.Tool{NewToolSpec(tool).LLMTool(), NewToolSpec(memory).LLMTool(), NewToolSpec(shell).LLMTool()}
					exec := executor.NewLLMExecutor(model, manager)
					if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleUser, Content: tc.prompt}); err != nil {
						t.Fatal(err)
					}
					started := time.Now()
					var answer string
					var calls []messages.ToolCall
					var usage []map[string]any
					recalled, evidence, exhausted := false, false, true
					// Tool turns are bounded; a final turn without tools lets the
					// model use the last results instead of counting a pending
					// tool call as a wrong answer.
					const toolTurns = 8
					for turn := 0; turn <= toolTurns; turn++ {
						options := []llms.CallOption{llms.WithTools(catalog)}
						if turn == toolTurns {
							options = nil
						}
						message, response, err := exec.Generate(ctx, options...)
						if err != nil {
							t.Fatal(err)
						}
						usage = append(usage, response.Choices[0].GenerationInfo)
						if len(message.ToolCalls) == 0 {
							answer, exhausted = message.Content, false
							break
						}
						for _, call := range message.ToolCalls {
							calls = append(calls, call)
							var result string
							var err error
							switch call.Name {
							case tool.Name():
								recalled = recalled || !tc.saved
								result, err = tool.Call(ctx, call.Arguments)
								evidence = evidence || strings.Contains(result, tc.expected)
							case memory.Name():
								recalled = recalled || tc.saved
								result, err = memory.Call(ctx, call.Arguments)
								evidence = evidence || strings.Contains(result, tc.expected)
							case shell.Name():
								result, err = shell.Call(ctx, call.Arguments)
							default:
								result = "Unknown tool"
							}
							if err != nil {
								t.Fatal(err)
							}
							if err := manager.AppendMessage(messages.Message{Role: messages.MessageRoleToolResult, ToolResults: []messages.ToolResult{{ToolCallID: call.ID, Name: call.Name, Content: result}}}); err != nil {
								t.Fatal(err)
							}
						}
					}
					hit := strings.Contains(strings.ReplaceAll(answer, ",", ""), tc.expected)
					outcome := "answered"
					switch {
					case hit:
					case exhausted:
						outcome = "turns_exhausted"
					case !recalled:
						outcome = "wrong_store"
					case !evidence:
						outcome = "recall_without_evidence"
					default:
						outcome = "evidence_not_used"
					}
					result := map[string]any{"outcome": outcome, "recalled": recalled, "evidence": evidence, "case": tc.name, "archive": archive, "repeat": repeat, "model": cfg.Model.Model, "prompt": tc.prompt, "expected": tc.expected, "hit": hit, "answer": answer, "calls": calls, "usage": usage, "latency_ms": time.Since(started).Milliseconds()}
					if output != "" {
						data, _ := json.MarshalIndent(result, "", "  ")
						if err := os.WriteFile(filepath.Join(output, fmt.Sprintf("%s-%t-%d.json", tc.name, archive, repeat)), data, 0600); err != nil {
							t.Fatal(err)
						}
					}
					t.Logf("archive=%t hit=%t outcome=%s calls=%d answer=%s", archive, hit, outcome, len(calls), answer)
					if (archive || tc.saved) && !hit {
						t.Error("failed to recover the recorded value")
					}
					if tc.name == "unrelated" && len(calls) != 0 {
						t.Error("unrelated task made unnecessary tool calls")
					}
				})
			}
		}
	}
}
