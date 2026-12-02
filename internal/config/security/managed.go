package security

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Whether others can change the administrator's settings, which stand over every profile's, or read the keys its .env holds: a folder a
// system such as NixOS writes the same as one a person keeps
func managed(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	dir := config.ManagedDir()
	if dir == "" {
		return nil, nil
	}
	by := "the administrator"
	if declarer, ok := cfg.Declarer(); ok {
		by = declarer.By
	}
	var out []security.Finding
	for _, name := range []string{"", "config.yaml", ".env", "managed.json"} {
		path := filepath.Join(dir, name)
		if !fsx.Exists(path) {
			continue
		}
		reach, err := security.Others(path)
		if err != nil {
			return nil, err
		}
		what := "the folder of the settings " + by + " sets for every profile"
		if name != "" {
			what = name + " of the settings " + by + " sets for every profile"
		}
		if reach.Write {
			finding := security.Finding{Key: "change:" + filepath.Base(path), Severity: security.High,
				Title: "Others can change the settings " + by + " sets",
				About: fmt.Sprintf("%s may change %s, %s. What it pins wins over every profile's settings, so they could turn the questions "+
					"before risky commands off or point icebath at a service of theirs.", reach.Subject(), path, what),
				Fix: "Let only the owner of " + path + " change it."}
			if security.Owned(path) {
				finding.Repairs = "Takes the right to change " + path + " away from everyone but its owner."
				finding.Repair = func(context.Context) (string, error) {
					if err := security.Unwritable(path); err != nil {
						return "", err
					}
					return "Only its owner may change " + path + " now.", nil
				}
			}
			out = append(out, finding)
		}
		if name == ".env" && everyone(path, reach) {
			finding := security.Finding{Key: "read:.env", Severity: security.High, Title: "Every user can read the keys " + by + " sets",
				About: fmt.Sprintf("%s may read %s, whose variables every profile reads over its own, keys among them.", reach.Subject(),
					path),
				Fix: "Let only the owner of " + path + " and the group icebath runs in read it."}
			if security.Owned(path) && runtime.GOOS != "windows" {
				finding.Repairs = "Takes the right to read " + path + " away from users outside its owner and its group."
				finding.Repair = func(context.Context) (string, error) {
					info, err := os.Stat(path)
					if err != nil {
						return "", err
					}
					if err := os.Chmod(path, info.Mode().Perm()&^fs.FileMode(0o007)); err != nil {
						return "", err
					}
					return "Only the owner and the group of " + path + " may read it now.", nil
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// Whether every user of the computer may read the file: its bits for others on Linux and macOS, whose group a system chooses on purpose,
// and any reach beyond its owner on Windows
func everyone(path string, reach security.Reach) bool {
	if runtime.GOOS == "windows" {
		return reach.Read
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0o004 != 0
}
