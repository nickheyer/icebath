package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	cleanup *cleanup.Cleanup
}

func Register(registry *status.Registry, c *cleanup.Cleanup) {
	registry.Register(report{cleanup: c})
}

// Disk cleanup of the profile among the facts of this computer: on or off, what it tracks and what it freed at every depth. Each kind, the
// last run and the next in the full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	s, err := r.cleanup.Status(cfg)
	row := status.Row{Label: "Disk cleanup"}
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
	case !cfg.GetBool(diskcleanupconfig.Enabled) && s.Tracked == 0:
		row.Value, row.Mark = "Off", status.Off
	default:
		row.Value = strs.Count(s.Tracked, "path") + " tracked, " + cleanup.Size(s.Size) + ", " + cleanup.Size(s.Freed) + " freed so far"
		row.Mark = status.Good
		if !cfg.GetBool(diskcleanupconfig.Enabled) {
			row.Value, row.Mark = "Off, "+row.Value, status.Off
		}
		if s.Last != nil && len(s.Last.Errors) > 0 {
			row.Mark = status.Warn
			row.Notes = append(row.Notes, "The last run could not delete "+strs.Count(len(s.Last.Errors), "path")+".")
		}
	}
	if ask.Depth != status.Brief && err == nil {
		for _, t := range s.Categories {
			row.Rows = append(row.Rows, status.Row{Label: strs.Capital(t.Category), Value: strs.Count(t.Count, "path") + ", " + cleanup.Size(t.Size)})
		}
		if s.Last != nil {
			row.Rows = append(row.Rows, status.Row{Label: "Last run", Value: s.Last.At.Local().Format(time.DateTime) + ", deleted " +
				strs.Count(s.Last.Deleted, "path") + ", freed " + cleanup.Size(s.Last.Freed)})
		}
		if !s.Next.IsZero() {
			row.Rows = append(row.Rows, status.Row{Label: "Next run", Value: s.Next.Local().Format(time.DateTime)})
		}
		row.Rows = append(row.Rows, status.Row{Label: "Record", Value: fsx.Tilde(cleanup.Path(cfg))})
	}
	return []status.Section{{Name: status.Computer, Rows: []status.Row{row}}}
}

// The audit log of disk cleanup, which the debug report carries the end of
func (report) Logs(cfg *config.Config) []status.Log {
	return []status.Log{{Title: "Disk cleanup", Path: cleanup.LogPath(cfg)}}
}
