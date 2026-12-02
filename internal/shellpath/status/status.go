package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/internal/status"
)

type report struct {
	shells *shellpath.ShellPath
}

func Register(host *status.Status, sh *shellpath.ShellPath) {
	host.Register(report{shells: sh})
}

// The icebath command in the report of the install: what the shells find as icebath at every depth, with each shell, the commands of the
// profiles and the completions under it in the full report, and what the first start after an install does while it does it
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	found := r.shells.Report(ctx)
	row := status.Row{Label: "Command", Value: "Not looked at", Mark: status.Plain}
	var under []status.Row
	for _, it := range found.Items {
		if it.Group == shellpath.GroupIcebath && (it.Key == "missing" || it.Key == "found" || it.Key == "other") {
			row.Value, row.Mark = it.Value, mark(it.State)
			if it.State != shellpath.Good {
				row.Notes = append(row.Notes, it.Detail, "/path sets your shells up.")
			}
			continue
		}
		if it.Group == shellpath.GroupIcebath && it.Key == "program" {
			continue
		}
		child := status.Row{Label: it.Title, Value: it.Value, Mark: mark(it.State)}
		if it.State == shellpath.Warn || it.State == shellpath.Bad {
			child.Notes = []string{it.Detail}
		}
		under = append(under, child)
	}
	if ask.Depth != status.Brief {
		row.Rows = under
	}
	rows := []status.Row{row}
	if found.Settling != "" {
		rows = append(rows, status.Row{Label: "First start", Value: found.Settling, Mark: status.Warn,
			Notes: []string{"icebath finishes its install the first time it starts, in the background."}})
	}
	return []status.Section{{Name: status.Icebath, Rows: rows}}
}

// Mark of a row of the report of the shells
func mark(state shellpath.State) status.Mark {
	switch state {
	case shellpath.Good:
		return status.Good
	case shellpath.Warn:
		return status.Warn
	case shellpath.Bad:
		return status.Bad
	}
	return status.Plain
}
