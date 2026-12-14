package app

import (
	"encoding/json"
	"fmt"

	todotools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// indents is the maximum subtask indentation depth.
const indents = 4

type views struct{}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

// Views renders the latest todo_list call in each reply as a task checklist.
func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: todotools.Name, Line: line, Result: checklist, Latest: true, Tasks: tasks}}
}

// tasks returns (completed, total, ok) from a todo_list result.
func tasks(call toolsapp.Call) (int, int, bool) {
	var result todotools.Result
	if call.Failed || !call.Decode(&result) || result.Summary.Total == 0 {
		return 0, 0, false
	}
	return result.Summary.Completed, result.Summary.Total, true
}

type arguments struct {
	Todos json.RawMessage `json:"todos"`
	Merge bool            `json:"merge"`
}

// written reports whether todos were provided, whether merge mode was used, and the item count.
func (a arguments) written() (bool, bool, int) {
	var todos []json.RawMessage
	if len(a.Todos) == 0 || string(a.Todos) == "null" {
		return false, false, 0
	}
	json.Unmarshal(a.Todos, &todos)
	return true, a.Merge, len(todos)
}

// line formats the one-line summary for a todo_list call.
func line(call toolsapp.Call) string {
	var args arguments
	call.Args(&args)
	written, merge, count := args.written()
	if call.Result == "" {
		switch {
		case !written:
			return "reading the task list"
		case merge:
			return "updating " + strs.Count(count, "task")
		}
		return "planning " + strs.Count(count, "task")
	}
	var result todotools.Result
	call.Decode(&result)
	total, done := result.Summary.Total, result.Summary.Completed
	progress := fmt.Sprintf("%d of %s done", done, strs.Count(total, "task"))
	switch {
	case !written && total > 0:
		return progress
	case !written:
		return "no tasks yet"
	case merge && total > 0 && done > 0:
		return "updated, " + progress
	case merge:
		return "updated " + strs.Count(count, "task")
	case total > 0 && done > 0:
		return progress
	}
	return strs.Count(count, "task")
}

// checklist renders the task list card, folding automatically once the reply ends with no open items.
func checklist(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var result todotools.Result
	if !call.Decode(&result) {
		return toolsapp.Failure(call, look)
	}
	if len(result.Todos) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No tasks", look)}
	}
	open := 0
	for _, item := range result.Todos {
		if item.Status == "pending" || item.Status == "in_progress" {
			open++
		}
	}
	settled := open == 0
	head := render.Heading("Tasks", look) + render.Dim(fmt.Sprintf(" · %d of %d open", open, len(result.Todos)), look)
	if call.Ended && open > 0 {
		head += render.Dim(" · reply ended with "+strs.Count(open, "task")+" remaining", look)
	}
	shown := &toolsapp.Shown{Head: head, Open: !call.Ended || !settled}
	if settled {
		dropped := 0
		for _, item := range result.Todos {
			if item.Status == "cancelled" {
				dropped++
			}
		}
		summary := strs.Count(len(result.Todos), "task") + " done"
		if dropped > 0 {
			summary = fmt.Sprintf("%d of %s done, %d dropped", len(result.Todos)-dropped, strs.Count(len(result.Todos), "task"), dropped)
		}
		shown.Folded = render.Good(look.Glyphs.Check+" "+summary, look)
	}
	for _, row := range tree(result.Todos) {
		depth := min(row.depth, indents)
		mark, paint := look.Glyphs.Todo, func(text string) string { return text }
		switch row.item.Status {
		case "completed":
			mark, paint = look.Glyphs.Done, func(text string) string { return render.Good(text, look) }
		case "in_progress":
			mark, paint = look.Glyphs.Active, func(text string) string { return render.Warm(text, look) }
		case "cancelled":
			mark, paint = look.Glyphs.Skip, func(text string) string { return render.Dim(text, look) }
		}
		for _, line := range render.Item(mark, []string{render.CleanLine(row.item.Content)}, max(width-space.Lead*depth, 1)) {
			shown.Rows = append(shown.Rows, render.Nested(depth, paint(line)))
		}
	}
	return shown
}

type node struct {
	item  todotools.Item
	depth int
}

// tree orders items depth-first under their parents, promoting orphans, self-parents, and cycles to the top level.
func tree(items []todotools.Item) []node {
	ids := map[string]bool{}
	for _, item := range items {
		ids[item.ID] = true
	}
	kids := map[string][]todotools.Item{}
	var roots []todotools.Item
	for _, item := range items {
		if item.Parent != "" && ids[item.Parent] && item.Parent != item.ID {
			kids[item.Parent] = append(kids[item.Parent], item)
		} else {
			roots = append(roots, item)
		}
	}
	var out []node
	seen := map[string]bool{}
	var walk func(item todotools.Item, depth int)
	walk = func(item todotools.Item, depth int) {
		if seen[item.ID] {
			return
		}
		seen[item.ID] = true
		out = append(out, node{item, depth})
		for _, kid := range kids[item.ID] {
			walk(kid, depth+1)
		}
	}
	for _, root := range roots {
		walk(root, 0)
	}
	for _, item := range items {
		if !seen[item.ID] {
			seen[item.ID] = true
			out = append(out, node{item: item})
		}
	}
	return out
}
