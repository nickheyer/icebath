package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	backup *backup.Backup
}

// Whether every database the features keep is whole, the snapshots and the archives read and hold what they say, and the folder of
// archives takes them
func Register(host *doctor.Doctor, bk *backup.Backup) {
	host.Register(checks{backup: bk})
}

// Longest the checks that read every database or a whole archive take
const long = 10 * time.Minute

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "backup.databases", Title: "Databases", Area: doctor.AreaStorage, Order: 30, Limit: long, Run: c.databases},
		{Name: "backup.snapshots", Title: "Snapshots", Area: doctor.AreaStorage, Order: 31, Run: c.snapshots},
		{Name: "backup.archives", Title: "Backups", Area: doctor.AreaStorage, Order: 32, Limit: long, Run: c.archives},
		{Name: "backup.folder", Title: "Folder of backups", Area: doctor.AreaStorage, Order: 33, Run: c.folder},
	}
}

// Every database a feature keeps against SQLite's check and its feature's own, said as the way back it has: a damaged database the
// feature's own check reports as it judges it, so this one tells only whether a snapshot holds a good copy, which Repair restores
func (c checks) databases(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	found, err := c.backup.Check(ctx)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "Every database the features keep is whole"}}, nil
	}
	var out []doctor.Finding
	for _, d := range found {
		of := d.Title
		if d.Profile != "" {
			of += " of " + d.Profile
		}
		detail := fsx.Tilde(d.Path) + ": " + d.Problem
		if d.Copy != "" {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "A good copy of " + of + " is in the snapshot " + d.Copy,
				Detail: detail, Fix: "Repair restores it from that snapshot, keeping a copy of the damaged file beside it.", Key: d.Path,
				Repair: c.mend(d.Path)})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: of + " is damaged and no snapshot holds a good copy", Detail: detail,
			Fix: "Mend it with the tool of the feature that keeps it, or restore an archive that holds it in /backups.", Key: d.Path})
	}
	return out, nil
}

// Restores the damaged database at the path from the newest snapshot holding a good copy
func (c checks) mend(path string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		found, err := c.backup.Mend(ctx, nil)
		if err != nil {
			return "", err
		}
		for _, d := range found {
			switch {
			case d.Path != path:
			case d.Restored != "":
				return "Restored " + fsx.Tilde(path) + " from the snapshot " + d.Restored + ".", nil
			case d.Failure != "":
				return "", fmt.Errorf("%s could not be restored: %s", fsx.Tilde(path), d.Failure)
			}
		}
		return fsx.Tilde(path) + " is whole now.", nil
	}
}

// Snapshots that do not read, are signed by no key that holds, or missed a database, and none kept at all
func (c checks) snapshots(context.Context, *config.Config) ([]doctor.Finding, error) {
	snapshots, err := c.backup.Snapshots()
	if err != nil {
		return nil, err
	}
	if len(snapshots) == 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: "No snapshot is kept", Key: "none",
			Fix: "Take one with /snapshot create, and keep On a schedule at Snapshot under Backups in /settings."}}, nil
	}
	var out []doctor.Finding
	for _, s := range snapshots {
		switch {
		case s.Manifest == nil:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The snapshot " + s.ID + " does not read", Detail: s.Problem,
				Fix: "Remove it in /snapshots.", Key: "unread:" + s.ID})
		case s.Signer == backup.Forged:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The snapshot " + s.ID + " changed after it was taken",
				Fix: "Remove it in /snapshots, and find out who else writes to icebath's folder.", Key: "forged:" + s.ID})
		}
	}
	newest := snapshots[0]
	if newest.Manifest != nil && len(newest.Manifest.Failed) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The newest snapshot missed " + strs.Count(len(newest.Manifest.Failed),
			"file"), Detail: newest.Manifest.Failed[0], Key: "missed",
			Fix: "Older snapshots are kept until one takes every file. Take another with /snapshot create once nothing writes the stores."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(len(snapshots), "snapshot") + " kept, each as it was taken"})
	}
	return out, nil
}

// Archives that do not read or whose signature fails, the newest one read whole against its digests, and a schedule that failed
func (c checks) archives(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	archives, err := c.backup.Archives()
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, a := range archives {
		switch {
		case a.Problem != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: a.Name() + " does not read", Detail: a.Problem,
				Fix: "Remove it in /backups, or move it out of " + fsx.Tilde(c.backup.Folder()) + ".", Key: "unread:" + a.Name()})
		case a.Signer == backup.Forged:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: a.Name() + " changed after it was signed",
				Fix: "Remove it in /backups and take another.", Key: "forged:" + a.Name()})
		}
	}
	for _, a := range archives {
		if a.Manifest == nil {
			continue
		}
		verdict, err := c.backup.Verify(ctx, a.Path, nil)
		if err != nil {
			return nil, err
		}
		if len(verdict.Problems) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The newest archive is not whole", Detail: verdict.Problems[0],
				Fix: "Take another with /backup create.", Key: "newest"})
		}
		break
	}
	if last, ok := c.backup.Last(); ok && last.Failure != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last scheduled backup failed", Detail: last.Failure, Key: "schedule",
			Fix: "Look at the folder of backups under Backups in /settings, then take one with /backup create to see it work."})
	}
	if len(archives) == 0 && cfg.GetString(backupconfig.Schedule) != backupconfig.Full {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "No archive is kept", Key: "none",
			Fix: "Take one with /backup create, or set On a schedule to Full archive under Backups in /settings."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(len(archives), "archive") + " kept, the newest whole"})
	}
	return out, nil
}

// Whether the folder of archives takes a file, and whether its disk has room for another archive as big as the newest
func (c checks) folder(context.Context, *config.Config) ([]doctor.Finding, error) {
	dir := c.backup.Folder()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of backups can't be made", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the user icebath runs as, or set Folder under Backups in /settings to another.",
			Key: "unwritable"}}, nil
	}
	probe, err := os.CreateTemp(dir, ".probe-")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of backups takes no files", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the user icebath runs as, or set Folder under Backups in /settings to another.",
			Key: "unwritable"}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	out := []doctor.Finding{{Status: doctor.Good, Text: "The folder of backups takes files", Detail: fsx.Tilde(dir)}}
	archives, err := c.backup.Archives()
	if err != nil || len(archives) == 0 {
		return out, nil
	}
	if free, _, ok := fsx.Disk(dir); ok && free < archives[0].Size {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The disk of the backups has no room for another archive",
			Detail: fmt.Sprintf("%s free, the newest archive %s", strs.Size(float64(free)), strs.Size(float64(archives[0].Size))),
			Fix:    "Free space on it, keep fewer archives under Backups in /settings, or set Folder to another disk.", Key: "room"})
	}
	if outside := c.backup.Folder(); !fsx.Within(fsx.Resolved(outside), fsx.Resolved(filepath.Dir(c.backup.SnapshotFolder()))) {
		out[0].Detail = fsx.Tilde(outside) + ", outside the settings folder"
	}
	return out, nil
}
