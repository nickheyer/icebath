package views

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Maximum command output lines shown expanded by default.
const outputOpen = 10

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views returns tool renderers for built-in Codex tools.
func (views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: codexapptransport.ToolCommand, Line: commandLine, Result: commandResult, Fails: true},
		{Tool: codexapptransport.ToolPatch, Line: patchLine, Result: patchResult},
		{Tool: codexapptransport.ToolPlan, Line: planLine, Result: planResult, Latest: true, Tasks: planTasks},
		{Tool: codexapptransport.ToolSearch, Line: searchLine},
		{Tool: codexapptransport.ToolView, Line: pathLine("path")},
		{Tool: codexapptransport.ToolDraw, Line: pathLine("prompt")},
	}
}

// commandLine formats the command line and working directory for display.
func commandLine(call toolsapp.Call) string {
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if !call.Args(&args) {
		return ""
	}
	line := render.CleanLine(args.Command)
	if cwd := render.CleanLine(fsx.Tilde(args.Cwd)); cwd != "" {
		line += " · in " + cwd
	}
	return line
}

// exitLine matches a trailing exit code line appended to command output, compiled on first use.
var exitLine = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\n?\[exit code (-?\d+)\]\s*$`) })

// commandResult formats command output and exit status, folding long output under the final line.
func commandResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	text := call.Result
	code := 0
	if found := exitLine().FindStringSubmatch(text); found != nil {
		code, _ = strconv.Atoi(found[1])
		text = text[:len(text)-len(found[0])]
	}
	switch strings.TrimSpace(text) {
	case codexapptransport.CommandSilent:
		return &toolsapp.Shown{Head: render.Dim("No output", look)}
	case codexapptransport.CommandRefused:
		return &toolsapp.Shown{Head: render.Warm("Refused, command did not run", look)}
	}
	rows := toolsapp.Text(text)
	head := render.Dim(strs.Count(len(rows), "line"), look)
	if code != 0 {
		head = render.Bad(fmt.Sprintf("Exit code %d", code), look)
	}
	shown := &toolsapp.Shown{Head: head, Rows: rows, Open: len(rows) <= outputOpen}
	if !shown.Open {
		shown.Folded = head + render.Dim(" · "+strings.TrimSpace(rows[len(rows)-1]), look)
	}
	return shown
}

type changes struct {
	Changes []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
}

// patchLine formats the target file path or modified file count.
func patchLine(call toolsapp.Call) string {
	var args changes
	if !call.Args(&args) || len(args.Changes) == 0 {
		return ""
	}
	if len(args.Changes) == 1 {
		change := args.Changes[0]
		path := render.CleanLine(fsx.Tilde(change.Path))
		switch change.Kind {
		case appserver.ChangeAdd:
			return "new " + path
		case appserver.ChangeDelete:
			return "removing " + path
		}
		return path
	}
	return strs.Count(len(args.Changes), "file")
}

// patchResult renders the file diff summary or failure details for a patch tool call.
func patchResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	if call.Failed || strings.TrimSpace(call.Display) == "" {
		return toolsapp.Failure(call, look)
	}
	rows := toolsapp.Diff(call.Display, width, look)
	return &toolsapp.Shown{Head: toolsapp.Changed(call.Display, look), Rows: rows, Open: len(rows) <= toolsapp.DiffShown, Keep: toolsapp.DiffShown}
}

// planTasks returns completed step count, total step count, and whether the plan contains steps.
func planTasks(call toolsapp.Call) (int, int, bool) {
	var plan appserver.Plan
	if !call.Args(&plan) || len(plan.Plan) == 0 {
		return 0, 0, false
	}
	done := 0
	for _, step := range plan.Plan {
		if step.Status == "completed" {
			done++
		}
	}
	return done, len(plan.Plan), true
}

// planLine summarizes completed vs. total plan steps.
func planLine(call toolsapp.Call) string {
	done, total, ok := planTasks(call)
	if !ok {
		return "0 steps"
	}
	return fmt.Sprintf("%d of %s done", done, strs.Count(total, "step"))
}

// planResult renders the plan checklist and explanation, expanded while steps remain incomplete.
func planResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var plan appserver.Plan
	if !call.Args(&plan) || len(plan.Plan) == 0 {
		return &toolsapp.Shown{Head: render.Dim("Plan is empty", look)}
	}
	done, total, _ := planTasks(call)
	shown := &toolsapp.Shown{Head: render.Heading("Plan", look) + render.Dim(fmt.Sprintf(" · %d of %d done", done, total), look),
		Open: done < total}
	if explanation := strings.TrimSpace(plan.Explanation); explanation != "" {
		for _, line := range toolsapp.Text(explanation) {
			shown.Rows = append(shown.Rows, render.Dim(line, look))
		}
	}
	for _, step := range plan.Plan {
		mark, paint := look.Glyphs.Todo, func(text string) string { return text }
		switch step.Status {
		case "completed":
			mark, paint = look.Glyphs.Done, func(text string) string { return render.Good(text, look) }
		case "inProgress":
			mark, paint = look.Glyphs.Active, func(text string) string { return render.Warm(text, look) }
		}
		for _, line := range render.Item(mark, []string{render.CleanLine(step.Step)}, width) {
			shown.Rows = append(shown.Rows, paint(line))
		}
	}
	if done == total {
		shown.Folded = render.Good(look.Glyphs.Check+" "+strs.Count(total, "step")+" done", look)
	}
	return shown
}

// searchLine extracts the trimmed web search query.
func searchLine(call toolsapp.Call) string {
	var args struct {
		Query string `json:"query"`
	}
	call.Args(&args)
	return render.CleanLine(args.Query)
}

// pathLine returns a line formatter reading the named argument, contracting home-relative paths when name is "path".
func pathLine(name string) func(call toolsapp.Call) string {
	return func(call toolsapp.Call) string {
		var args map[string]any
		call.Args(&args)
		text, _ := args[name].(string)
		if name == "path" && text != "" {
			return render.CleanLine(fsx.Tilde(text))
		}
		return render.CleanLine(text)
	}
}
