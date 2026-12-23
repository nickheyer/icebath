package security

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	backup *backup.Backup
}

// Register registers backup permission and storage security checks.
func Register(host *security.Security, bk *backup.Backup) {
	host.Register(checks{backup: bk})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "backup.readable", Title: "Backup permissions", Global: true, Run: c.readable},
		{Name: "backup.keys", Title: "Backup key storage", Global: true, Run: c.keys},
	}
}

// keys checks whether the archive directory is inside a git repository or writable by other users.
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
			Title: "Backup archives with secrets are inside a git repository",
			About: fmt.Sprintf("%s is inside the git repository at %s, so archives containing profile secrets could be committed and pushed.", folder, repo),
			Fix: "Set /settings " + backupconfig.Folder + " to a folder outside the repository, or turn off /settings " +
				backupconfig.Secrets + "."})
	}
	above, err := security.Replaceable(folder)
	if err != nil {
		return nil, err
	}
	if above != "" {
		out = append(out, security.Finding{Key: "replaceable", Severity: security.Medium,
			Title: "Other users can write to the backup archive directory",
			About: fmt.Sprintf("Other users can modify %s and replace the archive directory. Verify the signer prompt before restoring an archive signed by an unknown key.", above),
			Fix: "Set /settings " + backupconfig.Folder + " to a folder only your user can write, such as one inside your home " +
				"folder."})
	}
	return out, nil
}

// repository returns the enclosing git repository root for folder, or empty if none exists.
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

// readable checks whether other users can access backup archives, snapshots, or the signing key.
func (c checks) readable(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	add := func(key, path, what string, severity security.Severity) error {
		reach, err := security.Others(path)
		if err != nil || !reach.Open() || !security.Owned(path) {
			return err
		}
		// An archive's file name can come from anywhere, so the texts show the path without control characters.
		shown := backup.Shown(path)
		out = append(out, security.Finding{Key: key, Severity: severity, Title: "Others can " + reach.Said() + " " + what,
			About: fmt.Sprintf("%s can %s %s, which contains backed-up profile settings, sessions, and keys.", reach.Subject(),
				reach.Said(), shown),
			Fix: "Restrict permissions on " + shown + " to your user only.", Repairs: "Restricts permissions on " + shown +
				" and its contents to your user.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Restricted " + shown + " to your user only.", nil
			}})
		return nil
	}
	if err := add("archives", c.backup.Folder(), "the backup archive directory", security.High); err != nil {
		return nil, err
	}
	archives, err := c.backup.Archives()
	if err != nil {
		return nil, err
	}
	for _, a := range archives {
		if err := add("archive:"+a.Name(), a.Path, "archive "+backup.Shown(a.Name()), security.High); err != nil {
			return nil, err
		}
	}
	if err := add("snapshots", c.backup.SnapshotFolder(), "the snapshot directory", security.High); err != nil {
		return nil, err
	}
	if key := c.backup.KeyPath(); fsx.Exists(key) {
		if err := add("key", key, "the backup signing key", security.Medium); err != nil {
			return nil, err
		}
	}
	return out, nil
}
