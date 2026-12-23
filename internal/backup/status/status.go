package status

import (
	"context"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	backup *backup.Backup
}

func Register(host *status.Status, bk *backup.Backup) status.Registrant {
	told := report{backup: bk}
	host.Register(told)
	return told
}

// Sections returns backup, snapshot, and schedule status rows.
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
		snaps.Notes = []string{"A damaged database can't be restored without a snapshot. Take a snapshot with /snapshot create."}
	case snapshots[0].Manifest == nil:
		snaps.Value, snaps.Mark = "Newest snapshot is unreadable", status.Warn
	default:
		snaps.Value = "Last " + ago(snapshots[0].Manifest.Made)
		if len(snapshots[0].Manifest.Failed) > 0 {
			snaps.Mark = status.Warn
			snaps.Notes = []string{"Newest snapshot missed " + strs.Count(len(snapshots[0].Manifest.Failed), "file") + "."}
		}
	}
	schedule := status.Row{Label: "Schedule", Value: "Off", Mark: status.Off}
	if next, on := r.backup.Next(); on {
		what := "Snapshot"
		if cfg.GetString(backupconfig.Schedule) == backupconfig.Full {
			what = "Full archive"
		}
		schedule.Value, schedule.Mark = what+" every "+strs.Span(cfg.GetDuration(backupconfig.Every))+", next "+until(next), status.Good
		if last, ok := r.backup.Last(); ok && last.Failure != "" {
			schedule.Mark, schedule.Notes = status.Warn, []string{"Last run failed: " + backup.Shown(last.Failure)}
		}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Safety, Rows: []status.Row{backups, snaps}}}
	}
	backups.Rows = append(backups.Rows, status.Row{Label: "Stored", Value: strs.Count(len(archives), "archive")},
		status.Row{Label: "Folder", Value: filepath.Clean(r.backup.Folder())})
	var bytes int64
	for _, a := range archives {
		bytes += a.Size
	}
	if bytes > 0 {
		backups.Rows = append(backups.Rows, status.Row{Label: "Size", Value: strs.Size(float64(bytes))})
	}
	secrets := "Excluded"
	if cfg.GetBool(backupconfig.Secrets) {
		secrets = "Included"
	}
	backups.Rows = append(backups.Rows, status.Row{Label: "Keys and passwords", Value: secrets})
	if key := r.backup.PublicKey(); key != "" {
		backups.Rows = append(backups.Rows, status.Row{Label: "Signed with", Value: key})
	}
	snaps.Rows = append(snaps.Rows, status.Row{Label: "Stored", Value: strs.Count(len(snapshots), "snapshot") + " of " +
		strs.Number(float64(cfg.GetInt(backupconfig.Snapshots)))}, status.Row{Label: "Folder", Value: filepath.Clean(r.backup.SnapshotFolder())})
	before := map[string]string{backupconfig.Off: "None", backupconfig.Snapshot: "Snapshot",
		backupconfig.Full: "Snapshot and full archive"}[cfg.GetString(backupconfig.BeforeUpdate)]
	update := status.Row{Label: "Before an update", Value: before}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{backups, snaps, schedule, update}}}
}

// ago formats a past timestamp as a relative duration.
func ago(at time.Time) string {
	return strs.Rounded(time.Since(at)) + " ago"
}

// until formats a future timestamp as a relative duration, or "now" if already due.
func until(at time.Time) string {
	if left := time.Until(at); left > 0 {
		return "in " + strs.About(left)
	}
	return "now"
}
