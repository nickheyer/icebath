package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// setup is the note on a row for an item that setting up the shell path can change.
const setup = "/path setup configures your shells."

type report struct {
	shells *shellpath.ShellPath
}

// Register adds how shells find icebath, and the server's work once after an install, to host's icebath section.
func Register(host *status.Status, sh *shellpath.ShellPath) {
	host.Register(report{shells: sh})
}

// Sections reports whether the first icebath on PATH is this server's program, the other shell path items under it, and the server's
// work once after an install while it runs.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	found := r.shells.Report(ctx)
	row := status.Row{Label: "On PATH", Value: "Not checked", Mark: status.Plain}
	var under []status.Row
	for _, it := range found.Items {
		switch {
		case it.Group == shellpath.GroupIcebath && (it.Key == "missing" || it.Key == "found" || it.Key == "other"):
			row.Value, row.Mark = it.Value, mark(it.State)
			if it.State != shellpath.Good {
				row.Notes = append(row.Notes, it.Detail)
			}
			if it.Repairs {
				row.Notes = append(row.Notes, setup)
			}
			continue
		case it.Group == shellpath.GroupIcebath && it.Key == "embedded":
			row.Value, row.Notes = "Runs inside another program", []string{it.Detail}
			continue
		case it.Group == shellpath.GroupIcebath && it.Key == "program" && it.State == shellpath.Note:
			continue
		}
		child := status.Row{Label: it.Title, Value: it.Value, Mark: mark(it.State)}
		if it.State == shellpath.Warn || it.State == shellpath.Bad {
			child.Notes = []string{it.Detail}
			if it.Repairs {
				child.Notes = append(child.Notes, setup)
			}
		}
		under = append(under, child)
	}
	if ask.Depth != status.Brief {
		row.Rows = under
	}
	rows := []status.Row{row}
	if found.Settling != "" {
		rows = append(rows, status.Row{Label: "After install", Value: found.Settling, Mark: status.Plain,
			Notes: []string{"The server finishes the installer's requests in the background, once per install."}})
	}
	return []status.Section{{Name: status.Icebath, Rows: rows}}
}

// mark returns state's status mark.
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
