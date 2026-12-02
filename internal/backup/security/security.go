package security

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	backup *backup.Backup
}

// What makes the backups unsafe: archives, snapshots or the key that signs them that others can read or change
func Register(host *security.Security, bk *backup.Backup) {
	host.Register(checks{backup: bk})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "backup.readable", Title: "Who can open the backups", Global: true, Run: c.readable},
		{Name: "backup.keys", Title: "Where archives with keys are kept", Global: true, Run: c.keys},
	}
}

// Whether archives that hold keys and passwords lie in a git repository, where one could be committed and pushed with them, or in a
// folder others can put files into, so they could leave an archive for a restore
func (c checks) keys(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	archives, err := c.backup.Archives()
	if err != nil {
		return nil, err
	}
	keyed := 0
	for _, a := range archives {
		if a.Manifest != nil && a.Manifest.Secrets {
			keyed++
		}
	}
	folder := c.backup.Folder()
	var out []security.Finding
	if repo := repository(folder); repo != "" && (keyed > 0 || cfg.GetBool(backupconfig.Secrets)) {
		out = append(out, security.Finding{Key: "repository", Severity: security.High,
			Title: "Archives with keys are kept in a git repository",
			About: fmt.Sprintf("%s lies in the repository at %s, where an archive holding the keys of every profile could be committed and "+
				"pushed with the rest.", folder, repo),
			Fix: "Set Folder under Backups in /settings to a folder outside the repository, or turn off Keys and passwords there."})
	}
	above, err := security.Replaceable(folder)
	if err != nil {
		return nil, err
	}
	if above != "" {
		out = append(out, security.Finding{Key: "replaceable", Severity: security.Medium,
			Title: "Others can put files where the archives are kept",
			About: fmt.Sprintf("Others may change what %s holds, so they could swap the folder of archives for one of their own. A restore "+
				"asks before it writes back an archive another key signed, so read who signed one before you restore it.", above),
			Fix: "Set Folder under Backups in /settings to a folder only you may change, such as one in your home folder."})
	}
	return out, nil
}

// Top of the git repository the folder lies in, empty for none
func repository(folder string) string {
	for at := fsx.Resolved(folder); ; at = filepath.Dir(at) {
		if fsx.Lexists(filepath.Join(at, ".git")) {
			return at
		}
		if filepath.Dir(at) == at {
			return ""
		}
	}
}

// Whether others can open the folder of archives, an archive in it, the snapshots or the key the backups are signed with: archives and
// snapshots hold the settings, sessions and keys of every profile, and the key makes a changed archive pass as this installation's own
func (c checks) readable(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	add := func(key, path, what string, severity security.Severity) error {
		reach, err := security.Others(path)
		if err != nil || !reach.Open() || !security.Owned(path) {
			return err
		}
		out = append(out, security.Finding{Key: key, Severity: severity, Title: "Others can " + reach.Said() + " " + what,
			About: fmt.Sprintf("%s may %s %s, which holds the settings, sessions and keys of the profiles it backs up.", reach.Subject(),
				reach.Said(), path),
			Fix: "Let only you into " + path + ".", Repairs: "Lets only you into " + path + " and everything in it.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Only you may open " + path + " now.", nil
			}})
		return nil
	}
	if err := add("archives", c.backup.Folder(), "the folder of archives", security.High); err != nil {
		return nil, err
	}
	archives, err := c.backup.Archives()
	if err != nil {
		return nil, err
	}
	for _, a := range archives {
		if err := add("archive:"+a.Name(), a.Path, "the archive "+a.Name(), security.High); err != nil {
			return nil, err
		}
	}
	if err := add("snapshots", c.backup.SnapshotFolder(), "the snapshots", security.High); err != nil {
		return nil, err
	}
	if key := c.backup.KeyPath(); fsx.Exists(key) {
		if err := add("key", key, "the key backups are signed with", security.Medium); err != nil {
			return nil, err
		}
	}
	return out, nil
}
