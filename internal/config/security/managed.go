package security

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// managed checks permissions on the administrator- or system-managed settings directory and its files.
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
		what := "the managed settings directory applied by " + by + " to all profiles"
		if name != "" {
			what = name + " in the settings managed by " + by + " for all profiles"
		}
		if reach.Write {
			finding := security.Finding{Key: "change:" + filepath.Base(path), Severity: security.High,
				Title: "Others can modify settings managed by " + by,
				About: fmt.Sprintf("%s can modify %s (%s). Pinned values override every profile's settings and could disable approval "+
					"prompts or redirect icebath to another service.", reach.Subject(), path, what),
				Fix: "Restrict write access on " + path + " to its owner."}
			if security.Owned(path) {
				finding.Repairs = "Removes write access on " + path + " for everyone except its owner."
				finding.Repair = func(context.Context) (string, error) {
					if err := security.Unwritable(path); err != nil {
						return "", err
					}
					return "Restricted write access on " + path + " to its owner.", nil
				}
			}
			out = append(out, finding)
		}
		if name == ".env" && everyone(path, reach) {
			finding := security.Finding{Key: "read:.env", Severity: security.High, Title: "All users can read keys set by " + by,
				About: fmt.Sprintf("%s can read %s, which overrides per-profile environment variables including keys.", reach.Subject(),
					path),
				Fix: "Restrict read access on " + path + " to its owner and icebath's group."}
			if security.Owned(path) && runtime.GOOS != "windows" {
				finding.Repairs = "Removes world read access on " + path + "."
				finding.Repair = func(context.Context) (string, error) {
					info, err := os.Stat(path)
					if err != nil {
						return "", err
					}
					if err := os.Chmod(path, info.Mode().Perm()&^fs.FileMode(0o007)); err != nil {
						return "", err
					}
					return "Restricted read access on " + path + " to its owner and group.", nil
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// everyone reports whether all local users can read path (world-readable on Unix, any non-owner read on Windows).
func everyone(path string, reach security.Reach) bool {
	if runtime.GOOS == "windows" {
		return reach.Read
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0o004 != 0
}
