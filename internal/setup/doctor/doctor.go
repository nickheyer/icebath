package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
)

type checks struct {
	setup *setup.Setup
}

// Register registers doctor checks for unconfigured required setup steps and incomplete setup runs.
func Register(host *doctor.Doctor, st *setup.Setup) {
	host.Register(checks{setup: st})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "setup.steps", Title: "First run", Area: doctor.AreaSettings, Order: 5, Run: c.steps}}
}

// steps reports missing required setup steps and unreadable or incomplete setup progress.
func (c checks) steps(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	caller := setup.Caller{Here: server.Here(ctx), Window: server.WindowID(ctx)}
	plan := c.setup.Plan(ctx, cfg, caller)
	var out []doctor.Finding
	for _, step := range plan.Needs {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: step.Title + " is not configured, so the agent cannot reply",
			Detail: strings.TrimSuffix(step.Found.Said, "."), Key: "needs:" + step.ID,
			Fix: "Run /setup " + step.ID + " in icebath, or open " + where(step) + "."})
	}
	progress, err := c.setup.Progress(cfg)
	switch {
	case err != nil:
		detail := doctor.Said(err)
		if !caller.Here {
			detail = "The setup progress file could not be read."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Setup progress file is unreadable", Detail: detail,
			Key: "progress", Fix: "Run /setup again in icebath to restart setup.",
			Repair: func(ctx context.Context) (string, error) {
				repairCaller := setup.Caller{Here: server.Here(ctx), Window: server.WindowID(ctx)}
				if _, _, err := c.setup.Mark(ctx, cfg, repairCaller, setup.MarkAgain, ""); err != nil {
					return "", err
				}
				return "First-run setup will restart next time icebath opens.", nil
			}})
	case !progress.Started.IsZero() && progress.Finished.IsZero() && len(plan.Left()) > 0:
		var left []string
		for _, row := range plan.Left() {
			left = append(left, row.Step.Title)
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "First-run setup is incomplete", Detail: strings.Join(left, ", "),
			Key: "unfinished", Fix: "Run /setup in icebath to continue, or /setup finish to complete it."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All required setup steps are configured"})
	}
	return out, nil
}

// where returns the user-facing command or settings path for step.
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
