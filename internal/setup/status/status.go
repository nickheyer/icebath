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

// How the first run of the profile stands, with icebath itself: finished, left half way, or not started, with what icebath needs that is not
// set up. In the full report every step and how it stands
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	plan := r.setup.Plan(ctx, cfg)
	progress, err := r.setup.Progress(cfg)
	row := status.Row{Label: "First run"}
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be read", status.Warn, []string{strs.Full(err.Error())}
	case plan.Finished:
		row.Value, row.Mark = "Finished "+progress.Finished.Local().Format("2 Jan 2006"), status.Good
	case !progress.Started.IsZero():
		row.Value, row.Mark = "Left before its end", status.Warn
		row.Notes = []string{"/setup continues where it stopped."}
	default:
		row.Value, row.Mark = "Not started", status.Off
	}
	for _, step := range plan.Needs {
		row.Mark = status.Bad
		row.Notes = append(row.Notes, step.Title+" is not set up, so the agent can't reply. /setup "+step.ID+" sets it up.")
	}
	if ask.Depth != status.Brief {
		for _, each := range plan.Shown() {
			row.Rows = append(row.Rows, status.Row{Label: each.Step.Title, Value: standing(each), Mark: marked(each)})
		}
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}

// How a step stands, in words
func standing(row firstrun.Row) string {
	said := map[firstrun.State]string{firstrun.Done: "Set up", firstrun.Gone: "Reviewed", firstrun.Skipped: "Skipped",
		firstrun.Due: "Waiting"}[row.State]
	if row.Proved {
		said += ", tried and working"
	}
	if row.Step.Found.Said != "" {
		said += ": " + strings.TrimSuffix(strs.Lower(row.Step.Found.Said), ".")
	}
	return said
}

// Mark of a step's row: set up or gone through is good, a step icebath needs waiting is bad, the rest is fine as it is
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
