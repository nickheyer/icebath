package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	teams *pipeline.Pipeline
}

func Register(registry *status.Registry, teams *pipeline.Pipeline) {
	registry.Register(report{teams: teams})
}

// The summaries of the profile's Teams meetings: whether they are made at every depth; the app, the address, the subscriptions and the
// meetings in the full report. Nothing for a profile that never set them up
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	if !pipeline.Used(cfg) {
		return nil
	}
	s := r.teams.Standing(cfg)
	row := status.Row{Label: "Teams meetings"}
	switch {
	case !s.Enabled:
		row.Value, row.Mark = "Off", status.Off
	case len(s.Problems) > 0:
		row.Value, row.Mark, row.Notes = "On, and it can't work", status.Bad, s.Problems
	case len(s.Warnings) > 0:
		row.Value, row.Mark, row.Notes = "On", status.Warn, s.Warnings
	default:
		row.Value, row.Mark = "On", status.Good
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	row.Rows = append(row.Rows, status.Row{Label: "App", Value: strs.Filled(s.Creds.Client, "None") + ", from " + s.Creds.From},
		status.Row{Label: "Posts to", Value: strs.Filled(s.Notify, "No address")})
	for _, sub := range s.Subscriptions {
		mark := status.Good
		if !sub.Live() {
			mark = status.Warn
		}
		row.Rows = append(row.Rows, status.Row{Label: "Subscription " + sub.ID, Value: sub.Resource + ", ends " +
			sub.Expires.Local().Format(time.DateTime), Mark: mark})
	}
	if tally := pipeline.Tally(s.Jobs); tally != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Meetings", Value: tally})
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
