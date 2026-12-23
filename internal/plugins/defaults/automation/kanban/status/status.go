package status

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	boards     *board.Boards
	dispatcher *dispatch.Dispatcher
}

func Register(registry *status.Registry, boards *board.Boards, dispatcher *dispatch.Dispatcher) {
	registry.Register(report{boards: boards, dispatcher: dispatcher})
}

// Status labels for each board column in display order.
var statuses = []struct{ name, said string }{{board.Triage, "in triage"}, {board.Todo, "to do"}, {board.Scheduled, "scheduled"},
	{board.Ready, "ready"}, {board.Running, "running"}, {board.Blocked, "blocked"}, {board.Review, "in review"}, {board.Done, "done"}}

// Sections reports task board summaries, dispatcher readiness, and per-board status counts.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	listed, err := r.boards.List(false)
	if err != nil {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Task boards", Value: "Unreadable", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	// Exclude uninitialized boards (including default before its database exists).
	listed = slices.DeleteFunc(listed, func(b board.Board) bool { return !r.boards.Made(b.Slug) })
	if len(listed) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Task boards", Mark: status.Off}}}}
	}
	_, running, _ := r.boards.Running(ctx)
	row := status.Row{Label: "Task boards", Value: strs.Count(len(listed), "board") + ", " + strs.Agreeing(running, "task", "runs", "run") +
		" now", Mark: status.Good}
	if wait := r.dispatcher.Presence(ask.Config.Profile()); wait != "" {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Full(wait))
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	if !ask.Config.GetBool(kanbanconfig.Enabled) {
		row.Rows = append(row.Rows, status.Row{Label: "Dispatcher", Value: "Disabled: ready tasks wait", Mark: status.Off})
	}
	current := r.boards.Current()
	for _, each := range listed {
		item := status.Row{Label: strs.Filled(each.Name, each.Slug)}
		if each.Slug == current {
			item.Label += ", current"
		}
		store, err := r.boards.Open(each.Slug)
		if err != nil {
			item.Value, item.Mark, item.Notes = "Failed to open", status.Bad, []string{strs.Full(err.Error())}
			row.Rows = append(row.Rows, item)
			continue
		}
		counts, err := store.Counts(ctx, false)
		if err != nil {
			item.Value, item.Mark, item.Notes = "Failed to read", status.Bad, []string{strs.Full(err.Error())}
			row.Rows = append(row.Rows, item)
			continue
		}
		var said []string
		for _, state := range statuses {
			if n := counts[state.name]; n > 0 {
				said = append(said, strs.Number(float64(n))+" "+state.said)
			}
		}
		item.Value = strs.Filled(strings.Join(said, ", "), "No tasks")
		if stuck := r.dispatcher.Stuck(each.Slug); stuck != "" {
			item.Mark = status.Warn
			item.Notes = append(item.Notes, strs.Full(stuck))
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
