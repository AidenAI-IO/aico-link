package devicecli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// WriteResult translates the Tools HTTP result to the CLI stdout contract.
// Use RawMessage so arrays, objects and numbers retain their JSON types.
func WriteResult(stdout io.Writer, output string) error {
	switch strings.TrimSpace(output) {
	case "", "ok":
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(output), &fields); err != nil || fields == nil {
		_, err := fmt.Fprintln(stdout, output)
		return err
	}
	if status, exists := fields["ok"]; exists {
		switch string(status) {
		case "false":
			var message string
			if json.Unmarshal(fields["error"], &message) == nil && strings.TrimSpace(message) != "" {
				return fmt.Errorf("%s", message)
			}
			return fmt.Errorf("device command failed: %s", output)
		case "true":
			delete(fields, "ok")
		}
	}
	delete(fields, "restored_from_return_entry")
	switch len(fields) {
	case 0:
		return nil
	case 1:
		for _, value := range fields {
			if len(value) > 0 && value[0] == '"' {
				var text string
				if err := json.Unmarshal(value, &text); err != nil {
					return err
				}
				_, err := io.WriteString(stdout, text)
				return err
			}
			return json.NewEncoder(stdout).Encode(value)
		}
	}
	return json.NewEncoder(stdout).Encode(fields)
}
