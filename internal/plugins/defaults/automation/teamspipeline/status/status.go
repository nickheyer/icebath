package status

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct {
	teams *pipeline.Pipeline
}

func Register(registry *status.Registry, teams *pipeline.Pipeline) {
	registry.Register(report{teams: teams})
}

// Sections reports Teams pipeline status for the profile when enabled or previously used.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	if !pipeline.Used(cfg) {
		return nil
	}
	s := r.teams.Standing(cfg)
	row := status.Row{Label: "Teams meetings"}
	switch {
	case !s.Enabled:
		row.Value, row.Mark = "Disabled", status.Off
	case len(s.Problems) > 0:
		row.Value, row.Mark, row.Notes = "Enabled (error)", status.Bad, s.Problems
	case len(s.Warnings) > 0:
		row.Value, row.Mark, row.Notes = "Enabled", status.Warn, s.Warnings
	default:
		row.Value, row.Mark = "Enabled", status.Good
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	app := strings.TrimSpace(s.Creds.Client)
	if app != "" && s.Creds.From != "" {
		app += ", from " + s.Creds.From
	}
	row.Rows = append(row.Rows, status.Row{Label: "App", Value: app}, status.Row{Label: "Posts to", Value: strings.TrimSpace(s.Notify)})
	for _, sub := range s.Subscriptions {
		mark := status.Good
		if !sub.Live() {
			mark = status.Warn
		}
		row.Rows = append(row.Rows, status.Row{Label: "Subscription " + sub.ID, Value: sub.Resource + ", expires " +
			sub.Expires.Local().Format(time.DateTime), Mark: mark})
	}
	if tally := pipeline.Tally(s.Jobs); tally != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Meetings", Value: tally})
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
