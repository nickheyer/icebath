package security

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct{}

// Register adds security checks for plaintext secrets in saved import files and writable import source paths.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "migrate.kept", Title: "Files saved by imports", Run: kept},
		{Name: "migrate.sources", Title: "External import sources", Run: sources},
	}
}

// Maximum file size scanned for plaintext secrets.
const largest = 4 << 20

// kept reports saved import directories with overly broad permissions and files containing plaintext secrets.
func kept(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	folder := filepath.Join(cfg.ProfileDir(cfg.Profile()), "migrate")
	if !fsx.IsDir(folder) {
		return nil, nil
	}
	var out []security.Finding
	if reach, err := security.Others(folder); err == nil && reach.Open() {
		out = append(out, security.Finding{Key: folder, Severity: security.Medium,
			Title: "Other users can access saved import files",
			About: reach.Subject() + " can " + reach.Said() + " " + filepath.Clean(folder) + ", which stores imported settings from other " +
				"agents that may reference your accounts and servers.",
			Fix: "Restrict directory permissions to owner-only.", Repairs: "Sets owner-only permissions on " + filepath.Clean(folder) + ".",
			Repair: func(context.Context) (string, error) {
				return "Set owner-only permissions on " + filepath.Clean(folder) + ".", security.Private(folder)
			}})
	}
	err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.Size() > largest {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || !redact.Holds(string(data)) {
			return nil
		}
		out = append(out, security.Finding{Key: path, Severity: security.High,
			Title: "Saved import file may contain a secret",
			About: filepath.Clean(path) + " was saved during an import and appears to contain a plaintext key or token that anyone reading " +
				"the file could use.",
			Fix: "Redact the key in the file, or delete the file.", Repairs: "Redacts detected keys in " + filepath.Clean(path) + ".",
			Repair: func(context.Context) (string, error) {
				current, err := os.ReadFile(path)
				if err != nil {
					return "", err
				}
				if err := fsx.Replace(path, migrate.Masked(path, current), 0o600); err != nil {
					return "", err
				}
				return "Redacted detected keys in " + filepath.Clean(path) + ".", nil
			}})
		return nil
	})
	return out, err
}

// sources reports previously imported source paths or parent directories writable by other users.
func sources(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	record, err := migrate.Read(cfg)
	if err != nil {
		return nil, err
	}
	var out []security.Finding
	for _, imp := range record.Places() {
		// A place stands while any import from it is not undone, even when its newest one is, and the next import from it trusts it.
		if _, ok := record.Last(imp.Source, imp.Place); !ok || imp.Place == "" || !fsx.Exists(imp.Place) {
			continue
		}
		reach, err := security.Others(imp.Place)
		if err != nil || !reach.Write {
			if above, err := security.Replaceable(imp.Place); err == nil && above != "" {
				out = append(out, security.Finding{Key: imp.Place, Severity: security.Medium,
					Title: "Other users can replace the " + imp.Title + " import source",
					About: "Other users can modify " + filepath.Clean(above) + " and replace " + filepath.Clean(imp.Place) +
						" with malicious servers or hooks that the next import would trust.",
					Fix: "Remove write permissions for others on " + filepath.Clean(above) + ", or undo the import with /migrate undo " + imp.Source + "."})
			}
			continue
		}
		place := imp.Place
		out = append(out, security.Finding{Key: place, Severity: security.High,
			Title: reach.Subject() + " can modify the " + imp.Title + " import source",
			About: reach.Subject() + " can modify " + filepath.Clean(place) + " and inject servers, hooks, or keys that the next import " +
				"would add to this profile.",
			Fix: "Remove write permissions for others on " + filepath.Clean(place) + ".", Repairs: "Removes write permissions for others on " + filepath.Clean(place) + ".",
			Repair: func(context.Context) (string, error) {
				return "Removed write permissions for others on " + filepath.Clean(place) + ".", security.Unwritable(place)
			}})
	}
	return out, nil
}
