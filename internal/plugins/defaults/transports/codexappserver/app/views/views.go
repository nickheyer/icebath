package views

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Output rows a command's result shows open. Longer output folds under its last line
const outputOpen = 10

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views shows the steps Codex runs with its own tools. A command is its line, then its ending and its output. A file change is its diff.
// A plan is a checklist, and a reply shows only the newest plan. A search is its query. A picture is its file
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

// commandLine gives the full command on one line, with the folder it runs in.
func commandLine(call toolsapp.Call) string {
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if !call.Args(&args) {
		return ""
	}
	line := strs.Line(args.Command)
	if args.Cwd != "" {
		line += " · in " + fsx.Tilde(args.Cwd)
	}
	return line
}

// Last line in the result when a command exited with a code
var exitLine = regexp.MustCompile(`\n?\[exit code (-?\d+)\]\s*$`)

// How the command ended and what it printed, folded when it printed much. A command that never ran says why
func commandResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	text := call.Result
	code := 0
	if found := exitLine.FindStringSubmatch(text); found != nil {
		code, _ = strconv.Atoi(found[1])
		text = text[:len(text)-len(found[0])]
	}
	switch strings.TrimSpace(text) {
	case codexapptransport.CommandSilent:
		return &toolsapp.Shown{Head: render.Dim("No output", look)}
	case codexapptransport.CommandRefused:
		return &toolsapp.Shown{Head: render.Warm("Refused, so it did not run", look)}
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

// The file a change makes, or how many it makes
func patchLine(call toolsapp.Call) string {
	var args changes
	if !call.Args(&args) || len(args.Changes) == 0 {
		return ""
	}
	if len(args.Changes) == 1 {
		change := args.Changes[0]
		switch change.Kind {
		case appserver.ChangeAdd:
			return "new " + fsx.Tilde(change.Path)
		case appserver.ChangeDelete:
			return "removing " + fsx.Tilde(change.Path)
		}
		return fsx.Tilde(change.Path)
	}
	return strs.Count(len(args.Changes), "file")
}

// patchResult shows the diff of the change under a head counting what it added and removed: open while it is short, otherwise folded under
// its first lines with a row that counts the rest. A refused or failed change shows its failure.
func patchResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	if call.Failed || strings.TrimSpace(call.Display) == "" {
		return toolsapp.Failure(call, look)
	}
	rows := toolsapp.Diff(call.Display, width, look)
	return &toolsapp.Shown{Head: toolsapp.Changed(call.Display, look), Rows: rows, Open: len(rows) <= toolsapp.DiffShown, Keep: toolsapp.DiffShown}
}

// Counts the plan's finished steps and all its steps. The last result is false when the plan has no steps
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

// Steps done of all
func planLine(call toolsapp.Call) string {
	done, total, ok := planTasks(call)
	if !ok {
		return "no steps"
	}
	return fmt.Sprintf("%d of %s done", done, strs.Count(total, "step"))
}

// planResult returns the plan as a checklist under its explanation, with the same marks as the todo tool's tasks, open while steps are
// left.
func planResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var plan appserver.Plan
	if !call.Args(&plan) || len(plan.Plan) == 0 {
		return &toolsapp.Shown{Head: render.Dim("The plan has no steps", look)}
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
		for _, line := range render.Item(mark, []string{step.Step}, width) {
			shown.Rows = append(shown.Rows, paint(line))
		}
	}
	if done == total {
		shown.Folded = render.Good(look.Glyphs.Check+" "+strs.Count(total, "step")+" done", look)
	}
	return shown
}

// The search query
func searchLine(call toolsapp.Call) string {
	var args struct {
		Query string `json:"query"`
	}
	call.Args(&args)
	return strings.TrimSpace(args.Query)
}

// Line for a call: the argument with the given name, where a path is shown from the home folder
func pathLine(name string) func(call toolsapp.Call) string {
	return func(call toolsapp.Call) string {
		var args map[string]any
		call.Args(&args)
		text, _ := args[name].(string)
		if name == "path" && text != "" {
			return fsx.Tilde(text)
		}
		return strings.TrimSpace(text)
	}
}
