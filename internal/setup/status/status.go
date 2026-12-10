package status

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	setup *setup.Setup
}

func Register(host *status.Status, st *setup.Setup) {
	host.Register(report{setup: st})
}

// Sections reports first-run setup progress and required steps for the active profile.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	plan := r.setup.Plan(ctx, cfg)
	progress, err := r.setup.Progress(cfg)
	row := status.Row{Label: "First run"}
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Unreadable", status.Warn, []string{strs.Full(err.Error())}
	case plan.Finished:
		row.Value, row.Mark = "Finished "+progress.Finished.Local().Format("2 Jan 2006"), status.Good
	case !progress.Started.IsZero():
		row.Value, row.Mark = "Incomplete", status.Warn
		row.Notes = []string{"Run /setup to continue."}
	default:
		row.Value, row.Mark = "Not started", status.Off
	}
	for _, step := range plan.Needs {
		row.Mark = status.Bad
		row.Notes = append(row.Notes, step.Title+" is not configured, so the agent cannot reply. Run /setup "+step.ID+".")
	}
	if ask.Depth != status.Brief {
		for _, each := range plan.Shown() {
			row.Rows = append(row.Rows, status.Row{Label: each.Step.Title, Value: standing(each), Mark: marked(each)})
		}
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}

// standing formats the status text for a setup step row.
func standing(row firstrun.Row) string {
	said := map[firstrun.State]string{firstrun.Done: "Set up", firstrun.Gone: "Reviewed", firstrun.Skipped: "Skipped",
		firstrun.Due: "Waiting"}[row.State]
	if row.Proved {
		said += ", verified"
	}
	if row.Step.Found.Said != "" {
		said += ": " + strings.TrimSuffix(strs.Lower(row.Step.Found.Said), ".")
	}
	return said
}

// marked maps a setup step row state to its status indicator.
func marked(row firstrun.Row) status.Mark {
	switch row.State {
	case firstrun.Done, firstrun.Gone:
		return status.Good
	case firstrun.Due:
		if row.Step.Needed {
			return status.Bad
		}
		return status.Off
	}
	return status.Off
}
