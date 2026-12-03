// How a window shows the memory tool: the file it writes and how many changes beside its title, each entry the write added, changed or
// removed under it, and why a write saved nothing in the words the tool told the person
package app

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/memory"
	notestools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: notestools.Name, Line: line, Result: result, Fails: true}}
}

// The file the call writes, with how many changes when it makes more than one
func line(call toolsapp.Call) string {
	var args struct {
		Target     string `json:"target"`
		Operations []any  `json:"operations"`
	}
	if !call.Args(&args) || args.Target != memory.Notes && args.Target != memory.User {
		return ""
	}
	text := memory.Title(args.Target)
	if n := len(args.Operations); n > 1 {
		text += " · " + strs.Count(n, "change")
	}
	return text
}

// What became of the write: the entries it added, changed and removed as the lines of a diff under how full the file is now, a write held
// for the person, or what the tool told the person in place of the reply
func result(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	if call.Failed {
		return toolsapp.Failure(call, look)
	}
	var r struct {
		Staged  bool     `json:"staged"`
		Usage   string   `json:"usage"`
		Added   []string `json:"added"`
		Removed []string `json:"removed"`
		Patched []struct {
			Before string `json:"before"`
			After  string `json:"after"`
		} `json:"patched"`
	}
	if !call.Decode(&r) {
		return told(call, look)
	}
	if r.Staged {
		return &toolsapp.Shown{Head: render.Warm("Waits for you on the Memory screen", look)}
	}
	var rows []string
	for _, added := range r.Added {
		rows = append(rows, render.Good("+ "+strs.Line(added), look))
	}
	for _, patch := range r.Patched {
		rows = append(rows, render.Bad("- "+strs.Line(patch.Before), look), render.Good("+ "+strs.Line(patch.After), look))
	}
	for _, removed := range r.Removed {
		rows = append(rows, render.Bad("- "+strs.Line(removed), look))
	}
	if len(rows) == 0 {
		return told(call, look)
	}
	head := render.Good("Saved", look)
	if full, _, ok := strings.Cut(r.Usage, ","); ok && strings.HasSuffix(full, "%") {
		head += render.Dim(" · "+full+" full", look)
	}
	return &toolsapp.Shown{Head: head, Rows: rows, Open: true}
}

// What the tool told the person of a write that changed nothing it lists, else that it saved
func told(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	if shown := toolsapp.Displayed(call, look); shown != nil {
		return shown
	}
	return &toolsapp.Shown{Head: render.Dim("Saved", look)}
}
