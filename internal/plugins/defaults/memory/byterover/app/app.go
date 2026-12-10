// Package app renders ByteRover tool results in the chat view.
package app

import (
	"strings"

	byterovermemory "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/memory"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// answerOpen is the maximum number of answer lines shown expanded by default.
const answerOpen = 12

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: byterovermemory.Query, Result: found},
		{Tool: byterovermemory.Curate, Result: saved},
		{Tool: byterovermemory.Status, Result: status},
	}
}

// found renders a search result with its line count, expanded when within answerOpen lines.
func found(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Result string `json:"result"`
	}
	if !call.Decode(&r) {
		return nil
	}
	if r.Result == byterovermemory.NothingFound {
		return &toolsapp.Shown{Head: render.Dim("Nothing relevant found", look)}
	}
	answer, cut := strings.CutSuffix(r.Result, byterovermemory.Cut)
	rows := toolsapp.Text(answer)
	if len(rows) == 0 {
		return &toolsapp.Shown{Head: render.Dim("Nothing relevant found", look)}
	}
	head := strs.Count(len(rows), "line")
	if cut {
		head += " · cut short"
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: rows, Open: len(rows) <= answerOpen}
}

func saved(_ toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	return &toolsapp.Shown{Head: render.Good("Saved to the knowledge tree", look)}
}

// status renders brv status output with the first line as the header.
func status(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Status string `json:"status"`
	}
	if !call.Decode(&r) {
		return nil
	}
	rows := toolsapp.Text(r.Status)
	if len(rows) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No status", look)}
	}
	return &toolsapp.Shown{Head: rows[0], Rows: rows[1:], Open: true}
}
