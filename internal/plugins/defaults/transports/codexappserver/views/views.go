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

// Rows of a command's output shown open. More fold under its last line
const outputOpen = 10

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// How a window shows the steps of Codex's own tools: a command as its line, then how it ended and what it printed. A change of files as
// its diff. A plan as a checklist, its newest alone in a reply. A search as what it looked for. A picture as its file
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

// The command's first line, with the folder it runs in
func commandLine(call toolsapp.Call) string {
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd"`
	}
	if !call.Args(&args) {
		return ""
	}
	line, _, more := strings.Cut(strings.TrimSpace(args.Command), "\n")
	if more {
		line += " ..."
	}
	if args.Cwd != "" {
		line += " · in " + fsx.Tilde(args.Cwd)
	}
	return line
}

// The line the result of a command that exited with a code ends with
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
	case "The command printed nothing.":
		return &toolsapp.Shown{Head: render.Dim("No output", look)}
	case "The command did not run: the user or a rule of icebath refused it.":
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

// The diff of the change open under a head counting what it added and removed. A change refused or failed says so
func patchResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	if call.Failed || strings.TrimSpace(call.Display) == "" {
		return toolsapp.Failure(call, look)
	}
	return &toolsapp.Shown{Head: toolsapp.Changed(call.Display, look), Rows: toolsapp.Diff(call.Display, look), Open: true}
}

// Marks of the steps of a plan under way and waiting, as its result writes them
const (
	stepGoing   = "[~] "
	stepWaiting = "[ ] "
)

// Steps done of all, false for a plan of none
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

// The plan as a checklist under its explanation, open while steps are left
func planResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var plan appserver.Plan
	if !call.Args(&plan) || len(plan.Plan) == 0 {
		return &toolsapp.Shown{Head: render.Dim("The plan holds no steps", look)}
	}
	done, total, _ := planTasks(call)
	shown := &toolsapp.Shown{Head: render.Heading("Plan", look) + render.Dim(fmt.Sprintf("  %d of %d done", done, total), look),
		Open: done < total}
	if explanation := strings.TrimSpace(plan.Explanation); explanation != "" {
		for _, line := range toolsapp.Text(explanation) {
			shown.Rows = append(shown.Rows, render.Dim(line, look))
		}
	}
	for _, step := range plan.Plan {
		switch step.Status {
		case "completed":
			shown.Rows = append(shown.Rows, render.Good(look.Glyphs.Check+" "+step.Step, look))
		case "inProgress":
			shown.Rows = append(shown.Rows, render.Warm(stepGoing+step.Step, look))
		default:
			shown.Rows = append(shown.Rows, stepWaiting+step.Step)
		}
	}
	if done == total {
		shown.Folded = render.Good(look.Glyphs.Check+" "+strs.Count(total, "step")+" done", look)
	}
	return shown
}

// What the search looked for
func searchLine(call toolsapp.Call) string {
	var args struct {
		Query string `json:"query"`
	}
	call.Args(&args)
	return strings.TrimSpace(args.Query)
}

// The line of a call that is the argument of the name, a path shown from the home folder
func pathLine(name string) func(call toolsapp.Call) string {
	return func(call toolsapp.Call) string {
		var args map[string]any
		call.Args(&args)
		text, _ := args[name].(string)
		if name == "path" && text != "" {
			return fsx.Tilde(text)
		}
		return strs.Head(strings.TrimSpace(text), 80)
	}
}
