package doctor

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/update"
)

// failingFor is how long update check failures persist before warning.
const failingFor = 3 * 24 * time.Hour

type checks struct {
	updater *update.Updater
}

func Register(host *doctor.Doctor, up *update.Updater) {
	host.Register(checks{updater: up})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "update.check", Title: "Newer versions", Area: doctor.AreaInstall, Order: 20, Run: c.check},
		{Name: "update.interrupted", Title: "Interrupted updates", Area: doctor.AreaInstall, Order: 21, Run: c.interrupted},
		{Name: "update.owed", Title: "Unfinished update steps", Area: doctor.AreaInstall, Order: 22, Run: c.owed},
		{Name: "update.channels", Title: "Install channels", Area: doctor.AreaInstall, Order: 23, Run: c.channels},
		{Name: "update.folder", Title: "Program folder", Area: doctor.AreaInstall, Order: 24, Run: c.folder},
		{Name: "update.fleet", Title: "Servers on older builds", Area: doctor.AreaInstall, Order: 25, Run: c.fleet},
	}
}

// fleet reports servers of this installation that still run an older build than the one installed on disk.
func (c checks) fleet(context.Context, *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, said := range c.updater.Standing().Stale {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "A server still runs an older build", Detail: said,
			Fix: "Run /update restart, or restart the server by hand.", Key: said,
			Repair: func(ctx context.Context) (string, error) {
				// Held as UpdateService.Restart holds the same restart.
				if err := server.Demand(ctx, server.CanLower, "Restarting the servers on an older build"); err != nil {
					return "", err
				}
				lines, err := c.updater.Restart(ctx, nil)
				return strings.Join(lines, " "), err
			}})
	}
	return findings, nil
}

// check reports available updates or persistent check failures.
func (c checks) check(context.Context, *config.Config) ([]doctor.Finding, error) {
	st := c.updater.Standing()
	o := st.Offer
	switch {
	case !st.Looking && !st.Offered:
		return []doctor.Finding{{Status: doctor.Note, Text: "Automatic update checks are disabled",
			Fix: "Enable Check for updates in /update, or run /update check now.", Key: "off"}}, nil
	case !st.Offered:
		return nil, nil
	case o.Failure != "" && time.Since(o.Checked) >= failingFor:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Update checks have failed for days", Detail: o.Failure,
			Fix: "Check the GitHub connection and proxy settings, then run /update check.",
			Key: "failing"}}, nil
	case o.Newer():
		return []doctor.Finding{{Status: doctor.Note, Text: "icebath " + o.Version + " is available", Detail: "this is " + st.Build.Shown(),
			Fix: o.Said(), Key: "newer"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Already on the latest version of " + st.Channel, Detail: st.Build.Shown()}}, nil
}

// interrupted reports incomplete binary swaps or unclosed update receipts.
func (c checks) interrupted(context.Context, *config.Config) ([]doctor.Finding, error) {
	what, ok := c.updater.Interrupted()
	if !ok {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "An icebath update was interrupted", Detail: what,
		Fix: "Choose Repair or use /update settle to finish the update or restore the previous version.", Key: "interrupted",
		Repair: func(ctx context.Context) (string, error) {
			// Held as UpdateService.Settle holds the same recovery.
			if err := server.Demand(ctx, server.CanLower, "Recovering an interrupted update"); err != nil {
				return "", err
			}
			return c.updater.Recover()
		}}}, nil
}

// owed reports unfinished post-update tasks or pending user actions.
func (c checks) owed(context.Context, *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	steps, failures, _ := c.updater.Owed()
	for _, step := range steps {
		why := failures[step]
		if why == "" {
			why = "This step runs on first startup of the new version."
		}
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Unfinished update step: " + step, Detail: why,
			Fix: "Choose Repair or use /update settle to try this step now.", Key: "step-" + step,
			Repair: func(ctx context.Context) (string, error) {
				// Held as UpdateService.Settle holds the same steps.
				if err := server.Demand(ctx, server.CanLower, "Finishing the steps of an update"); err != nil {
					return "", err
				}
				left, err := c.updater.Settle(ctx)
				if err != nil {
					return "", err
				}
				if len(left) > 0 {
					return "", fmt.Errorf("Still pending: %s. Start the new version of icebath first.", strings.Join(left, ", "))
				}
				return "Finished the remaining update steps.", nil
			}})
	}
	if last := c.updater.Standing().Last; last != nil {
		for _, action := range last.Actions {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "An update left a required action",
				Detail: action.Reason, Fix: action.Reason, Key: "action-" + action.Step + "-" + action.At.Format(time.RFC3339)})
		}
	}
	return findings, nil
}

// channels reports stale install channel records for missing installations.
func (c checks) channels(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, stale := range update.StaleRecords(cfg) {
		id := stale.ID
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Settings contain a channel for a removed install",
			Detail: stale.Why, Fix: "Run repair to remove it.", Key: id,
			Repair: func(context.Context) (string, error) {
				if err := update.ForgetRecords(cfg, []string{id}); err != nil {
					return "", err
				}
				return "Removed channel record for install " + id + ".", nil
			}})
	}
	return findings, nil
}

// folder verifies that self-updating installs can write to their program directory.
func (c checks) folder(context.Context, *config.Config) ([]doctor.Finding, error) {
	st := c.updater.Standing()
	if st.Install.Program == "" || st.Install.Steward != "" || st.Install.Method == install.Pinned {
		return nil, nil
	}
	dir := filepath.Dir(st.Install.Program)
	if st.Unwritable() {
		return []doctor.Finding{{Status: doctor.Fail, Text: "icebath cannot write to its program directory and cannot self-update",
			Detail: dir, Fix: st.Refusal, Key: "unwritable"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Program directory is writable", Detail: dir}}, nil
}
