// Package app renders memory tool calls and results in the chat view.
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

// line returns the target store title and change count when multiple operations exist.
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

// result renders memory diff lines and capacity usage, a pending notice if staged, or the fallback display message.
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
		return &toolsapp.Shown{Head: render.Warm("Waiting for approval on the Memory screen", look)}
	}
	// Wrap long entries aligned past the + or - prefix.
	var rows []string
	added := func(text string) {
		rows = append(rows, render.Item(render.Good("+", look), []string{render.Good(render.CleanLine(text), look)}, width)...)
	}
	removed := func(text string) {
		rows = append(rows, render.Item(render.Bad("-", look), []string{render.Bad(render.CleanLine(text), look)}, width)...)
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
	if full, _, ok := strings.Cut(r.Usage, ","); ok {
		if full = render.CleanLine(full); strings.HasSuffix(full, "%") {
			head += render.Dim(" · "+full+" full", look)
		}
	}
	return &toolsapp.Shown{Head: head, Rows: rows, Open: true}
}

// told falls back to the tool's display text or a dim Saved header.
func told(call toolsapp.Call, look theme.Theme) *toolsapp.Shown {
	if shown := toolsapp.Displayed(call, look); shown != nil {
		return shown
	}
	return &toolsapp.Shown{Head: render.Dim("Saved", look)}
}
