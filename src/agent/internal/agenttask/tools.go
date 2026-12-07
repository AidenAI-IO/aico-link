package agenttask

import (
	"encoding/json"

	langtools "github.com/tmc/langchaingo/tools"
)

// Tool carries a producer's bound operation or a reference to a registered
// runtime tool. Only its name is visible in task snapshots.
type Tool struct {
	name           string
	Implementation langtools.Tool
}

func (t Tool) Name() string                 { return t.name }
func (t Tool) MarshalJSON() ([]byte, error) { return json.Marshal(t.name) }
func (t *Tool) UnmarshalJSON(data []byte) error {
	t.Implementation = nil
	return json.Unmarshal(data, &t.name)
}

func NamedTools(names ...string) []Tool {
	var tools []Tool
	for _, name := range names {
		tools = append(tools, Tool{name: name})
	}
	return tools
}

func Bind(tool langtools.Tool) Tool { return Tool{name: tool.Name(), Implementation: tool} }
