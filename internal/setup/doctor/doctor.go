package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

type checks struct {
	setup *setup.Setup
}

// Registers the check of the first run: what icebath needs that the profile has not set up, said in words for a server nobody watches,
// and a first run left half way
func Register(host *doctor.Doctor, st *setup.Setup) {
	host.Register(checks{setup: st})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "setup.steps", Title: "First run", Area: doctor.AreaSettings, Order: 5, Run: c.steps}}
}

// Each step icebath needs that is not set up, with what its feature found and how to set it up; then a first run that started and was left
// before its end
func (c checks) steps(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	plan := c.setup.Plan(ctx, cfg)
	var out []doctor.Finding
	for _, step := range plan.Needs {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: step.Title + " is not set up, so the agent can't reply",
			Detail: strings.TrimSuffix(step.Found.Said, "."), Key: "needs:" + step.ID,
			Fix: "Type /setup " + step.ID + " in icebath to set it up, or open " + where(step) + "."})
	}
	progress, err := c.setup.Progress(cfg)
	switch {
	case err != nil:
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The progress of the first run does not read", Detail: doctor.Said(err),
			Key: "progress", Fix: "Type /setup again in icebath to start the first run over.",
			Repair: func(ctx context.Context) (string, error) {
				if _, _, err := c.setup.Mark(ctx, cfg, setup.MarkAgain, ""); err != nil {
					return "", err
				}
				return "The first run starts over the next time icebath opens.", nil
			}})
	case !progress.Started.IsZero() && progress.Finished.IsZero() && len(plan.Left()) > 0:
		var left []string
		for _, row := range plan.Left() {
			left = append(left, row.Step.Title)
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The first run was left before its end", Detail: strings.Join(left, ", "),
			Key: "unfinished", Fix: "Type /setup in icebath to go on where you were, or /setup finish to end it."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Everything icebath needs is set up"})
	}
	return out, nil
}

// Where the page of a step is, as a person finds it
func where(step firstrun.Step) string {
	switch {
	case step.Slash != "":
		return step.Slash
	case step.Area != "":
		return "/settings " + step.Area
	case step.Setting != "":
		return "/settings " + step.Setting
	}
	return "/setup"
}
