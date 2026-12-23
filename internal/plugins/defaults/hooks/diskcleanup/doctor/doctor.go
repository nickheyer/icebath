package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	cleanup *cleanup.Cleanup
}

func Register(registry *doctor.Registry, c *cleanup.Cleanup) {
	registry.Register(checks{cleanup: c})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "disk_cleanup.record", Title: "Disk cleanup", Area: doctor.AreaStorage, Order: 70, Run: c.record},
		{Name: "disk_cleanup.last", Title: "Last disk cleanup", Area: doctor.AreaStorage, Order: 71, Run: c.last},
	}
}

// record checks that the disk cleanup directory is writable, the tracking file parses, and reports any recovery events.
func (c checks) record(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(diskcleanupconfig.Enabled) {
		return nil, nil
	}
	var out []doctor.Finding
	if err := cleanup.Writable(cfg); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Disk cleanup directory is not writable", Detail: doctor.Said(err),
			Fix: "Ensure " + cleanup.Dir(cfg) + " is writable by icebath and has free disk space.", Key: "unwritable"})
	}
	if _, err := c.cleanup.Load(cfg); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Disk cleanup tracking file cannot be read", Detail: doctor.Said(err),
			Fix: "Check the file permissions on " + cleanup.Path(cfg) + ".", Key: "unread"})
	}
	if mend, ok := c.cleanup.Mended(cfg.Profile()); ok {
		finding := doctor.Finding{Status: doctor.Warn, Text: "Disk cleanup tracking file was corrupt and reset", Detail: cleanup.Path(cfg),
			Fix: "Track the paths you want cleaned again with /disk-cleanup track. Paths tracked before the reset are no longer managed.",
			Key: "fresh"}
		if mend.Copy {
			finding.Text, finding.Key = "Disk cleanup tracking file was corrupt and restored from backup", "copy"
			finding.Fix = "The backup reflects the previous state. Files created after that change are no longer tracked."
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Disk cleanup tracking file is readable and directory is writable"})
	}
	return out, nil
}

// last reports any deletion errors from the last cleanup run.
func (c checks) last(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	record, err := c.cleanup.Load(cfg)
	if err != nil || record.Last == nil || len(record.Last.Errors) == 0 {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Last disk cleanup failed to delete " + strs.Count(len(record.Last.Errors), "path"),
		Detail: strings.Join(record.Last.Errors, "\n"), Fix: "Check the permissions on those paths. " + cleanup.LogPath(cfg) + " has the details.",
		Key: "errors"}}, nil
}
