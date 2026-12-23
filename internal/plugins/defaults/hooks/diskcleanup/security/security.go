package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register registers security checks for disk cleanup.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "disk_cleanup.record", Title: "Disk cleanup record permissions", Run: record},
		{Name: "disk_cleanup.folders", Title: "Disk cleanup target folders", Run: folders},
	}
}

// record checks whether other users can write to the disk-cleanup state directory or tracking file.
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
	return []security.Finding{{Severity: security.High, Title: reach.Subject() + " can modify the disk-cleanup tracking record",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", allowing them to inject paths inside cleanup-eligible folders for " +
			"deletion on the next run.",
		Fix:     "Restrict the profile disk-cleanup folder permissions to your user only.",
		Repairs: "Restricts the disk-cleanup folder and tracking file permissions to your user only.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "Restricted disk-cleanup record permissions to your user.", nil
		}}}, nil
}

// folders checks whether disk cleanup targets session working folders and whether checkpoints are enabled.
func folders(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !cfg.GetBool(diskcleanupconfig.Enabled) || !cfg.GetBool(diskcleanupconfig.Sessions) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Low, Title: "Disk cleanup deletes agent-created files in session working folders",
		About: "Agent-created test and scratch files in project folders are deleted automatically after replies. Git-tracked and user-modified " +
			"files are excluded.",
		Fix: "Disable Session folders in Disk cleanup settings to exclude project directories."}
	if !cfg.GetBool(diskcleanupconfig.Checkpoints) {
		finding.Severity = security.Medium
		finding.About += " Checkpoint first is disabled, so /rollback cannot restore deleted files."
		finding.Fix += " Alternatively, enable Checkpoint first so /rollback can restore deleted files."
		finding.Repairs = "Enables Checkpoint first."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(diskcleanupconfig.Checkpoints, true); err != nil {
				return "", err
			}
			return "Enabled Checkpoint first for disk cleanup.", nil
		}
	}
	return []security.Finding{finding}, nil
}
