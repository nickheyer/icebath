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

// What imports of other agents' setups can make unsafe: a key left in clear in what an import kept for the person, and a folder brought in
// that others may change, whose changes the next import would bring in
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "migrate.kept", Title: "What imports kept for you", Run: kept},
		{Name: "migrate.sources", Title: "Setups brought in from other agents", Run: sources},
	}
}

// Size beyond which the check passes a kept file over unread
const largest = 4 << 20

// Files an import kept for the person, such as settings with no place here, that hold what reads as a key, which every kept file is
// written without, and the folder of them when others may open it
func kept(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	folder := filepath.Join(cfg.ProfileDir(cfg.Profile()), "migrate")
	if !fsx.IsDir(folder) {
		return nil, nil
	}
	var out []security.Finding
	if reach, err := security.Others(folder); err == nil && reach.Open() {
		out = append(out, security.Finding{Key: folder, Severity: security.Medium,
			Title: "Others may open what imports kept for you",
			About: reach.Subject() + " may " + reach.Said() + " " + fsx.Tilde(folder) + ", where imports keep the settings of other agents " +
				"that have no place here, which may name your accounts and servers.",
			Fix: "Make the folder the owner's alone.", Repairs: "Makes " + fsx.Tilde(folder) + " the owner's alone.",
			Repair: func(context.Context) (string, error) {
				return "Made " + fsx.Tilde(folder) + " the owner's alone.", security.Private(folder)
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
			Title: "A file an import kept holds what reads as a key",
			About: fsx.Tilde(path) + " was kept by an import of another agent's setup and holds what reads as a key or a token in clear, " +
				"which anyone who reads the file can use.",
			Fix: "Mask the key in the file, or remove the file.", Repairs: "Masks what reads as a key in " + fsx.Tilde(path) + ".",
			Repair: func(context.Context) (string, error) {
				current, err := os.ReadFile(path)
				if err != nil {
					return "", err
				}
				if err := fsx.Replace(path, migrate.Masked(path, current), 0o600); err != nil {
					return "", err
				}
				return "Masked what read as a key in " + fsx.Tilde(path) + ".", nil
			}})
		return nil
	})
	return out, err
}

// Folders and files setups were brought in from that others may change: what they put there the next import brings in, such as an MCP
// server that runs a program of theirs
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
					Title: "Others may swap the setup of " + imp.Title + " that icebath brings in again",
					About: "Others may change what " + fsx.Tilde(above) + " holds, so they could put a setup of their own where " +
						fsx.Tilde(imp.Place) + " is, with servers and hooks that run their programs, and the next import would bring it in.",
					Fix: "Take write from others on " + fsx.Tilde(above) + ", or take the import back with /migrate undo " + imp.Source + "."})
			}
			continue
		}
		place := imp.Place
		out = append(out, security.Finding{Key: place, Severity: security.High,
			Title: reach.Subject() + " may change the setup of " + imp.Title + " that icebath brings in again",
			About: reach.Subject() + " may change " + fsx.Tilde(place) + ", so they could add servers, hooks or keys of their own, " +
				"which the next import brings into this profile as if you had made them.",
			Fix: "Take write from others on " + fsx.Tilde(place) + ".", Repairs: "Takes write from others on " + fsx.Tilde(place) + ".",
			Repair: func(context.Context) (string, error) {
				return "Took write from others on " + fsx.Tilde(place) + ".", security.Unwritable(place)
			}})
	}
	return out, nil
}
