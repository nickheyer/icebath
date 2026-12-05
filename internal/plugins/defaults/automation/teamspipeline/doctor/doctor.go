package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	teams *pipeline.Pipeline
}

// What keeps the summaries of Teams meetings from working. Whether Microsoft signs the app in, answers it and reaches the receiver is
// Microsoft Graph's to check, msgraph.subscriptions and msgraph.reach
func Register(registry *doctor.Registry, teams *pipeline.Pipeline) {
	registry.Register(checks{teams: teams})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "teams_pipeline.setup", Title: "Teams meeting summaries", Area: doctor.AreaChats, Order: 95, Run: c.setup},
	}
}

// What keeps the summaries from working and what may, alpha's validation. Nothing for a profile that never set them up
func (c checks) setup(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !pipeline.Used(cfg) {
		return nil, nil
	}
	standing := c.teams.Standing(cfg)
	if !standing.Enabled {
		return []doctor.Finding{{Status: doctor.Note, Text: "Summaries of Teams meetings are off", Key: "off",
			Fix: "Turn them on with /teams-pipeline on when the meetings should be summarized."}}, nil
	}
	var out []doctor.Finding
	for _, problem := range standing.Problems {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Summaries of Teams meetings can't work", Detail: problem,
			Fix: strs.Full(problem), Key: problem})
	}
	for _, warning := range standing.Warnings {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Summaries of Teams meetings may not arrive", Detail: warning,
			Fix: strs.Full(warning), Key: warning})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Teams meetings are summarized",
			Detail: strs.Count(len(standing.Subscriptions), "subscription") + " live, through the app registration from " + standing.Creds.From})
	}
	return out, nil
}
