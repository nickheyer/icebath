package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	backup *backup.Backup
}

func Register(host *status.Status, bk *backup.Backup) {
	host.Register(report{backup: bk})
}

// The backups of the installation: when the last archive and the last snapshot were taken in the brief report. How many are kept, where,
// the schedule with its next run and the key they are signed with in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	archives, archivesErr := r.backup.Archives()
	snapshots, snapshotsErr := r.backup.Snapshots()
	backups := status.Row{Label: "Backups", Mark: status.Good}
	switch {
	case archivesErr != nil:
		backups.Value, backups.Mark, backups.Notes = "Can't be read", status.Bad, []string{strs.Full(archivesErr.Error())}
	case len(archives) == 0:
		backups.Value, backups.Mark = "No archive yet", status.Off
	default:
		backups.Value = "Last archive " + ago(archives[0].Modified)
	}
	snaps := status.Row{Label: "Snapshots", Mark: status.Good}
	switch {
	case snapshotsErr != nil:
		snaps.Value, snaps.Mark, snaps.Notes = "Can't be read", status.Bad, []string{strs.Full(snapshotsErr.Error())}
	case len(snapshots) == 0:
		snaps.Value, snaps.Mark = "None yet", status.Warn
		snaps.Notes = []string{"Nothing could be brought back if a store broke. Take one with /snapshot create."}
	case snapshots[0].Manifest == nil:
		snaps.Value, snaps.Mark = "The newest is unreadable", status.Warn
	default:
		snaps.Value = "Last " + ago(snapshots[0].Manifest.Made)
		if len(snapshots[0].Manifest.Failed) > 0 {
			snaps.Mark = status.Warn
			snaps.Notes = []string{"The newest snapshot missed " + strs.Count(len(snapshots[0].Manifest.Failed), "file") + "."}
		}
	}
	schedule := status.Row{Label: "Schedule", Value: "Off", Mark: status.Off}
	if next, on := r.backup.Next(); on {
		what := "A snapshot"
		if cfg.GetString(backupconfig.Schedule) == backupconfig.Full {
			what = "A full archive"
		}
		schedule.Value, schedule.Mark = what+" every "+strs.Span(cfg.GetDuration(backupconfig.Every))+", next "+until(next), status.Good
		if last, ok := r.backup.Last(); ok && last.Failure != "" {
			schedule.Mark, schedule.Notes = status.Warn, []string{"The last one failed: " + last.Failure}
		}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{backups, snaps}}}
	}
	backups.Rows = append(backups.Rows, status.Row{Label: "Kept", Value: strs.Count(len(archives), "archive")},
		status.Row{Label: "Folder", Value: fsx.Tilde(r.backup.Folder())})
	var bytes int64
	for _, a := range archives {
		bytes += a.Size
	}
	if bytes > 0 {
		backups.Rows = append(backups.Rows, status.Row{Label: "Size", Value: strs.Size(float64(bytes))})
	}
	held := "Left out"
	if cfg.GetBool(backupconfig.Secrets) {
		held = "Kept"
	}
	backups.Rows = append(backups.Rows, status.Row{Label: "Keys and passwords", Value: held})
	if key := r.backup.PublicKey(); key != "" {
		backups.Rows = append(backups.Rows, status.Row{Label: "Signed with", Value: strs.Head(key, 12) + "..."})
	}
	snaps.Rows = append(snaps.Rows, status.Row{Label: "Kept", Value: strs.Count(len(snapshots), "snapshot") + " of " +
		strs.Number(float64(cfg.GetInt(backupconfig.Snapshots)))}, status.Row{Label: "Folder", Value: fsx.Tilde(r.backup.SnapshotFolder())})
	before := map[string]string{backupconfig.Off: "Nothing", backupconfig.Snapshot: "A snapshot",
		backupconfig.Full: "A snapshot and a full archive"}[cfg.GetString(backupconfig.BeforeUpdate)]
	update := status.Row{Label: "Before an update", Value: before}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{backups, snaps, schedule, update}}}
}

// How long ago a moment was, in words
func ago(at time.Time) string {
	return strs.Rounded(time.Since(at)) + " ago"
}

// How long until a moment, in words, now for one passed
func until(at time.Time) string {
	if left := time.Until(at); left > 0 {
		return "in " + strs.About(left)
	}
	return "now"
}
