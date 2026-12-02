package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What disk cleanup may delete: who can change the record it deletes from, and the folders of yours it deletes in
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "disk_cleanup.record", Title: "Who can change what disk cleanup deletes", Run: record},
		{Name: "disk_cleanup.folders", Title: "Where disk cleanup deletes", Run: folders},
	}
}

// Whether people other than its owner may change the record or its folder: whoever can adds paths to it, which the next run deletes within
// the folders disk cleanup may clean in
func record(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(diskcleanupconfig.Enabled) {
		return nil, nil
	}
	var open []string
	var reach security.Reach
	for _, path := range []string{cleanup.Dir(cfg), cleanup.Path(cfg)} {
		found, err := security.Others(path)
		if err != nil {
			return nil, err
		}
		if found.Write {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, path)
		}
	}
	if len(open) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: reach.Subject() + " can change what disk cleanup deletes",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", so they can add paths of the profile's folder, the temporary " +
			"folder or the folders set for disk cleanup to it, which its next run deletes.",
		Fix:     "Make the disk cleanup folder of the profile yours alone.",
		Repairs: "Makes the disk cleanup folder of the profile and the record in it yours alone.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "The disk cleanup record is yours alone now.", nil
		}}}, nil
}

// Whether disk cleanup deletes in the folders sessions work in, the person's projects, and whether a checkpoint is taken first there
func folders(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(diskcleanupconfig.Enabled) || !cfg.GetBool(diskcleanupconfig.Sessions) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Low, Title: "Disk cleanup deletes files the agent made in the folders sessions work in",
		About: "Test and scratch files the agent made in your projects go without asking once its reply ends; files a git repository " +
			"tracks and files you changed since are never touched.",
		Fix: "Turn off Session folders in the Disk cleanup settings to keep it out of your projects."}
	if !cfg.GetBool(diskcleanupconfig.Checkpoints) {
		finding.Severity = security.Medium
		finding.About += " Snapshot first is off, so /rollback can't bring back what it deletes there."
		finding.Fix += " Or turn Snapshot first on, so /rollback brings back what it deletes."
		finding.Repairs = "Turns Snapshot first on."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(diskcleanupconfig.Checkpoints, true); err != nil {
				return "", err
			}
			return "Disk cleanup takes a checkpoint before it deletes from now on.", nil
		}
	}
	return []security.Finding{finding}, nil
}
