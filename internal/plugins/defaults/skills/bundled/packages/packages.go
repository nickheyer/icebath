// Python sets the scripts of skills run on, which a skill names in its deps: the document skills, Google Workspace and YouTube transcripts
package packages

import (
	_ "embed"

	"github.com/nickheyer/icebath/v2/internal/packages"
)

//go:embed extras.json
var extras []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Sets: packages.Extras(extras, map[string]packages.Shown{
		"documents": {Title: "Office documents", About: "Reads and writes Word, Excel, PowerPoint and PDF files", Feature: "Skills"},
		"google":    {Title: "Google Workspace", About: "Reaches Gmail, Calendar, Drive, Docs and Sheets", Feature: "Skills"},
		"youtube":   {Title: "YouTube transcripts", About: "Reads the transcripts of YouTube videos", Feature: "Skills"},
	})})
}
