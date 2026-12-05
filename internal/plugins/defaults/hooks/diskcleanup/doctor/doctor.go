package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Whether the record of what disk cleanup tracks reads and its folder takes writes, and whether it had to come back from its copy or begin
// again since icebath started. Nothing to say while disk cleanup is off and keeps no record
func (c checks) record(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(diskcleanupconfig.Enabled) {
		return nil, nil
	}
	var out []doctor.Finding
	if err := cleanup.Writable(cfg); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The folder of the disk cleanup record takes no writes", Detail: doctor.Said(err),
			Fix: "Make " + cleanup.Dir(cfg) + " writable by the user icebath runs as, or free some disk space.", Key: "unwritable"})
	}
	if _, err := c.cleanup.Load(cfg); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The disk cleanup record can't be read", Detail: doctor.Said(err),
			Fix: "Check the file permissions on " + cleanup.Path(cfg) + ".", Key: "unread"})
	}
	if mend, ok := c.cleanup.Mended(cfg.Profile()); ok {
		finding := doctor.Finding{Status: doctor.Warn, Text: "The disk cleanup record did not read and began again", Detail: cleanup.Path(cfg),
			Fix: "Track your paths again with /disk-cleanup track, because the earlier tracked paths are no longer cleaned.", Key: "fresh"}
		if mend.Copy {
			finding.Text, finding.Key = "The disk cleanup record did not read and came back from its copy", "copy"
			finding.Fix = "The copy holds what was tracked before the last change; what the agent made since is no longer tracked."
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The disk cleanup record reads and its folder takes writes"})
	}
	return out, nil
}

// Whether the last run of disk cleanup failed to delete something
func (c checks) last(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	record, err := c.cleanup.Load(cfg)
	if err != nil || record.Last == nil || len(record.Last.Errors) == 0 {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The last disk cleanup could not delete " + strs.Count(len(record.Last.Errors), "path"),
		Detail: strings.Join(record.Last.Errors, "; "), Fix: "Check the permissions of those paths; cleanup.log says more.", Key: "errors"}}, nil
}
