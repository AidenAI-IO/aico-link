package agent

import (
	"embed"
	"io/fs"
)

// Require the generated entry points even when the HTML files already exist.
// Run bash scripts/build-agent-webui.sh from the repository root before building.
//
//go:embed web_ui web_ui/assets/app.js web_ui/assets/app.css web_ui/assets/workspace.css web_ui/assets/assets/capture-worklet-*.js
var embeddedWebUI embed.FS

var webUIFiles = mustWebUISubFS()

var webUI = mustReadWebUIFile("index.html")

func mustWebUISubFS() fs.FS {
	files, err := fs.Sub(embeddedWebUI, "web_ui")
	if err != nil {
		panic("open embedded web UI: " + err.Error())
	}
	return files
}

func mustReadWebUIFile(name string) string {
	data, err := fs.ReadFile(webUIFiles, name)
	if err != nil {
		panic("read embedded web UI file " + name + ": " + err.Error())
	}
	return string(data)
}
