package security

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// What imports of other agents' setups can make unsafe: a key left in clear in what an import kept for the user, and a folder brought in
// that others may change, whose changes the next import would bring in
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "migrate.kept", Title: "Files stored by imports", Run: kept},
		{Name: "migrate.sources", Title: "Setups brought in from other agents", Run: sources},
	}
}

// Size beyond which the check passes a kept file over unread
const largest = 4 << 20

// kept reports files an import saved for the user, such as settings without a place here, that contain what looks like a key, which no
// kept file should contain, and their folder when others can open it.
func kept(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	folder := filepath.Join(cfg.ProfileDir(cfg.Profile()), "migrate")
	if !fsx.IsDir(folder) {
		return nil, nil
	}
	var out []security.Finding
	if reach, err := security.Others(folder); err == nil && reach.Open() {
		out = append(out, security.Finding{Key: folder, Severity: security.Medium,
			Title: "Others can open the files stored by imports",
			About: reach.Subject() + " may " + reach.Said() + " " + filepath.Clean(folder) + ", where imports store other agents' settings " +
				"that icebath can't use. They may mention your accounts and servers.",
			Fix: "Make the folder the owner's alone.", Repairs: "Makes " + filepath.Clean(folder) + " the owner's alone.",
			Repair: func(context.Context) (string, error) {
				return "Made " + filepath.Clean(folder) + " the owner's alone.", security.Private(folder)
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
			Title: "A file stored by an import appears to contain a key",
			About: filepath.Clean(path) + " was stored when another agent's setup was imported. It appears to contain a plaintext key or token, " +
				"which anyone who reads the file can use.",
			Fix: "Mask the key in the file, or remove the file.", Repairs: "Masks what reads as a key in " + filepath.Clean(path) + ".",
			Repair: func(context.Context) (string, error) {
				current, err := os.ReadFile(path)
				if err != nil {
					return "", err
				}
				if err := fsx.Replace(path, migrate.Masked(path, current), 0o600); err != nil {
					return "", err
				}
				return "Masked what read as a key in " + filepath.Clean(path) + ".", nil
			}})
		return nil
	})
	return out, err
}

// sources reports the import source folders and files that others can change: the next import brings in whatever they put there, such as an
// MCP server that runs their program.
func sources(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	record, err := migrate.Read(cfg)
	if err != nil {
		return nil, err
	}
	var out []security.Finding
	for _, imp := range record.Places() {
		if imp.State == migrate.Undone || imp.Place == "" || !fsx.Exists(imp.Place) {
			continue
		}
		reach, err := security.Others(imp.Place)
		if err != nil || !reach.Write {
			if above, err := security.Replaceable(imp.Place); err == nil && above != "" {
				out = append(out, security.Finding{Key: imp.Place, Severity: security.Medium,
					Title: "Others can replace the " + imp.Title + " setup that icebath brings in again",
					About: "Others may change the contents of " + filepath.Clean(above) + ", so they could replace " +
						filepath.Clean(imp.Place) + " with their own setup, with servers and hooks that run their programs, and the next import would bring it in.",
					Fix: "Take write from others on " + filepath.Clean(above) + ", or take the import back with /migrate undo " + imp.Source + "."})
			}
			continue
		}
		place := imp.Place
		out = append(out, security.Finding{Key: place, Severity: security.High,
			Title: reach.Subject() + " can change the " + imp.Title + " setup that icebath brings in again",
			About: reach.Subject() + " may change " + filepath.Clean(place) + ", so they could add their own servers, hooks or keys, " +
				"which the next import brings into this profile as if you had made them.",
			Fix: "Take write from others on " + filepath.Clean(place) + ".", Repairs: "Takes write from others on " + filepath.Clean(place) + ".",
			Repair: func(context.Context) (string, error) {
				return "Took write from others on " + filepath.Clean(place) + ".", security.Unwritable(place)
			}})
	}
	return out, nil
}
