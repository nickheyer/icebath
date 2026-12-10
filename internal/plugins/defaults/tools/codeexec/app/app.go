// Package app renders execute_code tool calls and output in the UI.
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

// outputOpen is the maximum number of output rows shown unfolded.
const outputOpen = 10

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: codeexectools.Name, Line: line, Result: result, Fails: true}}
}

// line returns the first non-blank line of code and the total line count.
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

// ran decodes the execute_code JSON result for display.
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

// result renders execution status, duration, tool calls, output, and spilled-file references.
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
		parts = append(parts, render.Warm(sentence(r.Error, "Stopped early"), look))
	default:
		parts = append(parts, render.Bad(sentence(raised(strs.Filled(r.Summary, r.Error)), "Execution failed"), look))
	}
	if r.Duration > 0 {
		parts = append(parts, render.Dim(strs.Span(time.Duration(r.Duration*float64(time.Second)).Round(100*time.Millisecond)), look))
	}
	if r.Calls > 0 {
		parts = append(parts, render.Dim(strs.Count(r.Calls, "tool call"), look))
	}
	head := strings.Join(parts, render.Dim(" · ", look))
	var failure []string
	if r.Status != "success" {
		for _, line := range toolsapp.Text(strs.Filled(r.Summary, r.Error)) {
			failure = append(failure, render.Bad(line, look))
		}
	}
	var notes []string
	if n := len(r.ToolErrors); n > 0 {
		notes = append(notes, fmt.Sprintf("%s failed during script execution", strs.Count(n, "tool call")))
		for _, failed := range r.ToolErrors {
			notes = append(notes, render.Nested(1, strs.Line(failed.Error)))
		}
	}
	if r.Kernel != nil && r.Kernel.StateLost {
		notes = append(notes, "Python restarted; state from earlier calls was lost")
	}
	noted := toolsapp.Notes(look, notes...)
	shown := &toolsapp.Shown{Head: head, Rows: append(append(noted, rows...), failure...), Open: len(rows)+len(failure) <= outputOpen}
	if r.Spill != "" {
		shown.Kept, shown.Open = []toolsapp.KeptText{{Path: r.Spill, From: len(noted), To: len(noted) + len(rows)}}, false
	}
	if !shown.Open {
		shown.Folded = head + render.Dim(" · "+lastRow(rows), look)
	}
	return shown
}

// lastRow returns the last non-blank trimmed line from rows, or "".
func lastRow(rows []string) string {
	for _, row := range slices.Backward(rows) {
		if row = strings.TrimSpace(row); row != "" {
			return row
		}
	}
	return ""
}

// raised extracts the final exception line from a Python traceback.
func raised(text string) string {
	if !strings.HasPrefix(strings.TrimSpace(text), "Traceback") {
		return text
	}
	return strs.Last(text)
}

// sentence returns the opening sentence from the first line of text, or fallback if blank.
func sentence(text, fallback string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if first = strs.Opening(first); first == "" {
		return fallback
	}
	return strs.Full(first)
}
