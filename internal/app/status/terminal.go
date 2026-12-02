package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
)

// The terminal icebath runs in, in the full report
type terminalRow struct{}

// The terminals icebath runs in, the one it shows in and tmux around it, each set up or what it does not give the app, and how it is known;
// none where it runs in no terminal it knows
func (terminalRow) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	sys := termsetup.Here(ctx)
	var rows []status.Row
	for _, t := range termsetup.Detect(sys) {
		row := status.Row{Label: "Terminal", Value: t.Name + ", every key reaches the app", Mark: status.Good, Notes: []string{"Known as " +
			t.Known + "."}}
		if plan := termsetup.Setup(t, sys); !plan.Done() {
			row.Value, row.Mark = t.Name, status.Warn
			switch {
			case termsetup.Remote(sys) && t.ID != "tmux":
				row.Value, row.Mark = t.Name+", on the computer you connect from", status.Plain
			case plan.Refused != "":
				// What the setup refuses to change, which the person changes as the refusal says
				if len(plan.Missing) > 0 {
					row.Value += ", without " + strs.And(plan.Missing)
				}
				row.Notes = append(row.Notes, plan.Refused)
			case len(plan.Missing) > 0:
				row.Value += ", without " + strs.And(plan.Missing)
				row.Notes = append(row.Notes, "/terminal-setup sets it up.")
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return []status.Section{{Name: Section, Title: title, Order: order, Rows: rows}}
}
