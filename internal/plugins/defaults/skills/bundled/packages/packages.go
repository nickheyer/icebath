// Python dependency extras required by bundled document, Google Workspace, and YouTube transcript skills.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	bundledconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/bundled/config"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"documents": {Title: "Office documents", About: "Reads and writes Word, Excel, PowerPoint, and PDF files", Feature: "Skills",
			Section: bundledconfig.Key},
		"google": {Title: "Google Workspace", About: "Connects to Gmail, Calendar, Drive, Docs, and Sheets", Feature: "Skills",
			Section: bundledconfig.Key},
		"youtube": {Title: "YouTube transcripts", About: "Fetches transcripts from YouTube videos", Feature: "Skills",
			Section: bundledconfig.Key},
	})})
}
