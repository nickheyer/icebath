// How the chat shows the tools of ByteRover: what a search found folded under how long it is, a save as saved, and the status brv gives
// under its first line
package app

import (
	"strings"

	byterovermemory "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/memory"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// Lines of an answer that show without being unfolded, and the most shown before the rest is counted
	answerOpen = 12
	answerRows = 80
)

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

// The answer of a search, folded when it is long, cut short when the model was handed only its start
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
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: toolsapp.Clip(rows, answerRows, look), Open: len(rows) <= answerOpen}
}

func saved(_ toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	return &toolsapp.Shown{Head: render.Good("Saved to the knowledge tree", look)}
}

// What brv says of the tree: its first line the head, the rest under it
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
