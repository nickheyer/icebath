package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	backup *backup.Backup
}

// Register adds doctor checks for feature databases, snapshots, archives, and the backup folder.
func Register(host *doctor.Doctor, bk *backup.Backup) {
	host.Register(checks{backup: bk})
}

// long bounds expensive full-database and full-archive verification checks.
const long = 10 * time.Minute

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "backup.databases", Title: "Databases", Area: doctor.AreaStorage, Order: 30, Limit: long, Run: c.databases},
		{Name: "backup.snapshots", Title: "Snapshots", Area: doctor.AreaStorage, Order: 31, Run: c.snapshots},
		{Name: "backup.archives", Title: "Backups", Area: doctor.AreaStorage, Order: 32, Limit: long, Run: c.archives},
		{Name: "backup.folder", Title: "Directory", Area: doctor.AreaStorage, Order: 33, Run: c.folder},
	}
}

// databases checks every feature database and reports whether a valid snapshot copy is available for repair.
func (c checks) databases(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	found, err := c.backup.Check(ctx)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "All databases are intact"}}, nil
	}
	var out []doctor.Finding
	for _, d := range found {
		of := d.Title
		if d.Profile != "" {
			of += " (" + d.Profile + ")"
		}
		detail := filepath.Clean(d.Path) + ": " + d.Problem
		if d.Copy != "" {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Valid copy of " + of + " is available in snapshot " + d.Copy,
				Detail: detail, Fix: "Repair restores it from that snapshot while saving a copy of the damaged file nearby.", Key: d.Path,
				Repair: c.mend(d.Path)})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: of + " is damaged and no snapshot contains a valid copy", Detail: detail,
			Fix: "Repair it using its feature tool, or restore an archive that holds it with /backup restore.", Key: d.Path})
	}
	return out, nil
}

// mend returns a repair handler that restores only the damaged database at path from the newest valid snapshot.
func (c checks) mend(path string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		d, damaged, err := c.backup.MendPath(ctx, path)
		if err != nil {
			return "", err
		}
		switch {
		case !damaged:
			return filepath.Clean(path) + " is now intact.", nil
		case d.Restored != "":
			return "Restored " + filepath.Clean(path) + " from snapshot " + d.Restored + ".", nil
		case d.Failure != "":
			return "", fmt.Errorf("Failed to restore %s: %s", filepath.Clean(path), d.Failure)
		default:
			return filepath.Clean(path) + " is now intact.", nil
		}
	}
}

// snapshots checks snapshot readability, signatures, completeness, and presence.
func (c checks) snapshots(context.Context, *config.Config) ([]doctor.Finding, error) {
	snapshots, err := c.backup.Snapshots()
	if err != nil {
		return nil, err
	}
	if len(snapshots) == 0 {
		return []doctor.Finding{{Status: doctor.Warn, Text: "No snapshots found", Key: "none",
			Fix: "Create a snapshot with /snapshot create, and set /settings " + backupconfig.Schedule + " to " + backupconfig.Snapshot +
				"."}}, nil
	}
	var out []doctor.Finding
	for _, s := range snapshots {
		switch {
		case s.Manifest == nil:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Snapshot " + backup.Shown(s.ID) + " is unreadable",
				Detail: backup.Shown(s.Problem), Fix: "Remove it with /snapshot remove " + backup.Shown(s.ID) + ".", Key: "unread:" + s.ID})
		case s.Signer == backup.Forged:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Snapshot " + backup.Shown(s.ID) + " was modified after creation",
				Fix: "Remove it with /snapshot remove " + backup.Shown(s.ID) + " and find out what else changed the icebath folder.",
				Key: "forged:" + s.ID})
		}
	}
	newest := snapshots[0]
	if newest.Manifest != nil && len(newest.Manifest.Failed) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Newest snapshot missed " + strs.Count(len(newest.Manifest.Failed),
			"file"), Detail: backup.Shown(newest.Manifest.Failed[0]), Key: "missed",
			Fix: "Older snapshots are retained until one captures every file. Create another with /snapshot create when stores are idle."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(len(snapshots), "snapshot") + " retained, all intact"})
	}
	return out, nil
}

// archives checks archive readability, signatures, full verification for the newest archive, and scheduled backup status.
func (c checks) archives(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	archives, err := c.backup.Archives()
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	for _, a := range archives {
		name := backup.Shown(a.Name())
		switch {
		case a.Problem != "":
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " is unreadable", Detail: backup.Shown(a.Problem),
				Fix: "Remove it with /backup remove " + name + ", or move it out of " + filepath.Clean(c.backup.Folder()) + ".",
				Key: "unread:" + a.Name()})
		case a.Signer == backup.Forged:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: name + " was modified after signing",
				Fix: "Remove it with /backup remove " + name + " and create a new archive with /backup create.", Key: "forged:" + a.Name()})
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Newest archive failed verification",
				Detail: backup.Shown(verdict.Problems[0]),
				Fix:    "Create a new archive with /backup create.", Key: "newest"})
		}
		break
	}
	if last, ok := c.backup.Last(); ok && last.Failure != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Last scheduled backup failed", Detail: backup.Shown(last.Failure),
			Key: "schedule",
			Fix: "Check the backup folder with /settings " + backupconfig.Folder + ", then run /backup create to test."})
	}
	if len(archives) == 0 && cfg.GetString(backupconfig.Schedule) != backupconfig.Full {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "No archives found", Key: "none",
			Fix: "Create a full backup with /backup create, or set /settings " + backupconfig.Schedule + " to " + backupconfig.Full + "."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Count(len(archives), "archive") + " retained, newest verified"})
	}
	return out, nil
}

// folder verifies the backup directory is writable and has free space for at least one more archive.
func (c checks) folder(context.Context, *config.Config) ([]doctor.Finding, error) {
	dir := c.backup.Folder()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Backup folder cannot be created", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the icebath user, or change /settings " + backupconfig.Folder + ".",
			Key: "unwritable"}}, nil
	}
	probe, err := os.CreateTemp(dir, ".probe-")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Backup folder is not writable", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the icebath user, or change /settings " + backupconfig.Folder + ".",
			Key: "unwritable"}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	out := []doctor.Finding{{Status: doctor.Good, Text: "Backup folder is writable", Detail: filepath.Clean(dir)}}
	archives, err := c.backup.Archives()
	if err != nil || len(archives) == 0 {
		return out, nil
	}
	if free, _, ok := fsx.Disk(dir); ok && free < archives[0].Size {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Backup disk does not have enough space for another archive",
			Detail: fmt.Sprintf("%s free, newest archive is %s", strs.Size(float64(free)), strs.Size(float64(archives[0].Size))),
			Fix: "Free disk space, keep fewer archives with /settings " + backupconfig.Keep + ", or move /settings " + backupconfig.Folder +
				" to another disk.", Key: "room"})
	}
	if outside := c.backup.Folder(); !fsx.Within(fsx.Resolved(outside), fsx.Resolved(filepath.Dir(c.backup.SnapshotFolder()))) {
		out[0].Detail = filepath.Clean(outside) + ", outside settings directory"
	}
	return out, nil
}
