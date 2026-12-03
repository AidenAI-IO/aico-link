package agent

import _ "embed"

// debugHTML is the React diagnostics workspace served at /debug.
//
//go:embed web_ui/debug.html
var debugHTML string
