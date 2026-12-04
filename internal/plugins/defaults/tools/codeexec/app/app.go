// How the window shows execute_code: the script's first line and its length beside the title, then how it ended, how long it took, the tools
// it called and what it printed
package app

import (
	"fmt"
	"slices"
	"strings"
	"time"

	codeexectools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/codeexec/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Rows of output a run shows unfolded
const outputOpen = 10

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: codeexectools.Name, Line: line, Result: result, Fails: true}}
}

// The script's first line that is not blank, with how many lines it has when it has more
func line(call toolsapp.Call) string {
	var args struct {
		Code string `json:"code"`
	}
	if !call.Args(&args) {
		return ""
	}
	lines := toolsapp.Text(args.Code)
	if len(lines) == 0 {
		return ""
	}
	first := strings.TrimSpace(lines[0])
	if len(lines) > 1 {
		first += " · " + strs.Count(len(lines), "line")
	}
	return first
}

// What one run comes to, as far as the window shows it
type ran struct {
	Status   string  `json:"status"`
	Output   string  `json:"output"`
	ExitCode int     `json:"exit_code"`
	Error    string  `json:"error"`
	Summary  string  `json:"user_summary"`
	Calls    int     `json:"tool_calls_made"`
	Duration float64 `json:"duration_seconds"`
	Spill    string  `json:"stdout_spill_path"`
	Kernel   *struct {
		StateLost bool `json:"state_lost"`
	} `json:"kernel"`
	ToolErrors []struct {
		Error string `json:"error"`
	} `json:"tool_errors"`
}

// How the run ended, how long it took and the tools it called, over what it printed. A failure heads it with what went wrong
func result(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r ran
	if !call.Decode(&r) {
		return toolsapp.Failure(call, look)
	}
	rows := toolsapp.Text(r.Output)
	var parts []string
	switch r.Status {
	case "success":
		if len(rows) == 0 {
			parts = append(parts, render.Dim("No output", look))
		} else {
			parts = append(parts, render.Dim(strs.Count(len(rows), "line"), look))
		}
	case "timeout", "interrupted":
		parts = append(parts, render.Warm(sentence(r.Error, "It stopped before it finished"), look))
	default:
		parts = append(parts, render.Bad(sentence(raised(strs.Filled(r.Summary, r.Error)), "It failed"), look))
	}
	if r.Duration > 0 {
		parts = append(parts, render.Dim(strs.Span(time.Duration(r.Duration*float64(time.Second)).Round(100*time.Millisecond)), look))
	}
	if r.Calls > 0 {
		parts = append(parts, render.Dim(strs.Count(r.Calls, "tool call"), look))
	}
	head := strings.Join(parts, render.Dim(" · ", look))
	var notes []string
	if n := len(r.ToolErrors); n > 0 {
		notes = append(notes, fmt.Sprintf("%s of the script failed", strs.Count(n, "tool call")))
		for _, failed := range r.ToolErrors {
			notes = append(notes, "  "+strs.Line(failed.Error))
		}
	}
	if r.Spill != "" {
		notes = append(notes, "Only the start and end are kept here. All of it is in "+r.Spill)
	}
	if r.Kernel != nil && r.Kernel.StateLost {
		notes = append(notes, "Python started over, so what earlier runs kept is gone")
	}
	shown := &toolsapp.Shown{Head: head, Rows: append(toolsapp.Notes(look, notes...), rows...), Open: len(rows) <= outputOpen}
	if !shown.Open {
		shown.Folded = head + render.Dim(" · "+lastRow(rows), look)
	}
	return shown
}

// Last row that is not blank, trimmed, such as what a run printed last, found from the end. Empty when every row is blank
func lastRow(rows []string) string {
	for _, row := range slices.Backward(rows) {
		if row = strings.TrimSpace(row); row != "" {
			return row
		}
	}
	return ""
}

// What a Python traceback comes to: its last line, the exception raised. Any other text as it is
func raised(text string) string {
	if !strings.HasPrefix(strings.TrimSpace(text), "Traceback") {
		return text
	}
	return strs.Last(text)
}

// First sentence of the first line of a text, the fallback when it is blank
func sentence(text, fallback string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if first = strs.Opening(first); first == "" {
		return fallback
	}
	return strs.Full(first)
}
