package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
)

type checks struct {
	setup *setup.Setup
}

// Register registers doctor checks for unconfigured required setup steps and incomplete setup runs.
func Register(host *doctor.Doctor, st *setup.Setup) {
	host.Register(checks{setup: st})
}

// Checks returns the first-run check.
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
			Fix: fix(step)})
	}
	progress, err := c.setup.Progress(cfg)
	switch {
	case err != nil:
		detail := doctor.Said(err)
		if !caller.Here {
			detail = "The setup progress file could not be read."
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Setup progress file is unreadable", Detail: detail,
			Key: "progress", Fix: "Run /setup again to start setup over.",
			Repair: func(ctx context.Context) (string, error) {
				repairCaller := setup.Caller{Here: server.Here(ctx), Window: server.WindowID(ctx)}
				if _, _, err := c.setup.Mark(ctx, cfg, repairCaller, setup.MarkAgain, ""); err != nil {
					return "", err
				}
				return "First-run setup starts over, and setup is due again.", nil
			}})
	case !progress.Started.IsZero() && progress.Finished.IsZero() && len(plan.Left()) > 0:
		var left []string
		for _, row := range plan.Left() {
			left = append(left, row.Step.Title)
		}
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "First-run setup is incomplete", Detail: strings.Join(left, ", "),
			Key: "unfinished", Fix: "Run /setup start to continue, or /setup finish to complete it."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All required setup steps are configured"})
	}
	return out, nil
}

// fix tells the user how to configure step: the slash command or settings that configure it, and /setup with the step, which says
// what it needs.
func fix(step firstrun.Step) string {
	look := "/setup " + step.ID
	switch {
	case step.Slash != "":
		return "Configure it with " + step.Slash + ", or run " + look + " to see what it needs."
	case step.Area != "":
		return "Configure it with /settings " + step.Area + ", or run " + look + " to see what it needs."
	case step.Setting != "":
		return "Configure it with /settings " + step.Setting + ", or run " + look + " to see what it needs."
	}
	return "Run " + look + " to see what it needs."
}
