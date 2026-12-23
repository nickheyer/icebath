package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	teams *pipeline.Pipeline
}

// Register adds the Teams meeting summary doctor check (Graph auth and reachability are checked by msgraph).
func Register(registry *doctor.Registry, teams *pipeline.Pipeline) {
	registry.Register(checks{teams: teams})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "teams_pipeline.setup", Title: "Teams meeting summaries", Area: doctor.AreaChats, Order: 95, Run: c.setup},
	}
}

// setup checks Teams pipeline health if the feature is enabled or has saved state.
func (c checks) setup(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !pipeline.Used(cfg) {
		return nil, nil
	}
	standing := c.teams.Standing(cfg)
	if !standing.Enabled {
		return []doctor.Finding{{Status: doctor.Note, Text: "Teams meeting summaries are disabled", Key: "off",
			Fix: "Run /teams-pipeline on to enable automatic meeting summaries."}}, nil
	}
	var out []doctor.Finding
	for _, problem := range standing.Problems {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Teams meeting summaries cannot run", Detail: problem,
			Fix: strs.Full(problem), Key: problem})
	}
	for _, warning := range standing.Warnings {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Teams meeting summaries may miss meetings", Detail: warning,
			Fix: strs.Full(warning), Key: warning})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Teams meeting summaries are active",
			Detail: strs.Count(len(standing.Subscriptions), "subscription") + " active (app registration from " + standing.Creds.From + ")"})
	}
	return out, nil
}
