// How a window shows the ByteRover tools: a search answer under its line count, folded when long, a save as a short confirmation, and the
// brv status with its first line as the head
package app

import (
	"strings"

	byterovermemory "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover/memory"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// answerOpen is the number of lines of an answer that show without being unfolded.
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

// found shows a search answer under its line count, open when it fits in answerOpen lines and folded otherwise. The head marks an answer
// cut to the model's context budget as cut short, and a search that found nothing shows a dim note.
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

// status shows the status that brv reports, with its first line as the head and the rest below it. An empty status shows a dim note.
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
