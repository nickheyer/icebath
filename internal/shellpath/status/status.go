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

// Sections reports the icebath binary command, shell PATH details, and any active first-start task.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	found := r.shells.Report(ctx)
	row := status.Row{Label: "Command", Value: "Not checked", Mark: status.Plain}
	var under []status.Row
	for _, it := range found.Items {
		if it.Group == shellpath.GroupIcebath && (it.Key == "missing" || it.Key == "found" || it.Key == "other") {
			row.Value, row.Mark = it.Value, mark(it.State)
			if it.State != shellpath.Good {
				row.Notes = append(row.Notes, it.Detail, "/path configures your shells.")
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
			Notes: []string{"icebath completes post-install setup in the background on first startup."}})
	}
	return []status.Section{{Name: status.Icebath, Rows: rows}}
}

// mark converts a shellpath.State to a status.Mark.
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
