// How a window shows the memory tool: the file it writes and how many changes beside its title, each entry the write added, changed or
// removed under it, and why a write saved nothing in the words the tool told the user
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

// line returns the title for the memory file that the call writes, and the change count when the call makes more than one change. It
// returns an empty string when the arguments do not target a memory file.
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

// result shows what the write did: the entries it added, changed and removed as diff lines under how full the file is, a note for a write
// that waits for the user, or the text that the tool displayed to the user in place of the result. A failed call shows its failure.
func result(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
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
	// A long entry wraps under its own text, past its + or - mark
	var rows []string
	added := func(text string) {
		rows = append(rows, render.Item(render.Good("+", look), []string{render.Good(strs.Line(text), look)}, width)...)
	}
	removed := func(text string) {
		rows = append(rows, render.Item(render.Bad("-", look), []string{render.Bad(strs.Line(text), look)}, width)...)
	}
	for _, entry := range r.Added {
		added(entry)
	}
	for _, patch := range r.Patched {
		removed(patch.Before)
		added(patch.After)
	}
	for _, entry := range r.Removed {
		removed(entry)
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

// told shows the text that the tool displayed to the user for a write with no listed changes or an unreadable result, and otherwise a
// dim head that says the write saved
func told(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	if shown := toolsapp.Displayed(call, look); shown != nil {
		return shown
	}
	return &toolsapp.Shown{Head: render.Dim("Saved", look)}
}
