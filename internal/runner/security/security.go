package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"runtime"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct{}

// Register registers security checks for automation scripts and the run ledger.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "runner.scripts", Title: "Automation scripts", Run: scripts},
		{Name: "runner.ledger", Title: "Run ledger", Run: ledger}}
}

// ledger checks whether other local users can read the profile run ledger database.
func ledger(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "runs", "executions.db")
	if !fsx.IsFile(path) {
		return nil, nil
	}
	reach, err := security.Others(path)
	if err != nil || !reach.Open() {
		return nil, err
	}
	return []security.Finding{{Severity: security.Medium, Title: "Others can read the run ledger",
		About: reach.Subject() + " may read " + path + ", which contains undelivered run results and each run's prompt.",
		Fix:   "Restrict " + path + " to your user.", Repairs: "Makes " + path + " readable only by you.",
		Repair: func(context.Context) (string, error) {
			if err := security.Private(path); err != nil {
				return "", err
			}
			return "Only you may read " + path + " now.", nil
		}}}, nil
}

// scripts checks whether other local users can write to the automation scripts directory or files, downgrading to Low severity if a
// parent directory already blocks access.
func scripts(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	dir := runner.Scripts(cfg)
	if !fsx.IsDir(dir) {
		return nil, nil
	}
	closed := false
	if runtime.GOOS != "windows" {
		for _, above := range []string{cfg.Dir(), cfg.ProfileDir(cfg.Profile())} {
			reach, err := security.Others(above)
			if err != nil {
				return nil, err
			}
			closed = closed || !reach.Open()
		}
	}
	var out []security.Finding
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		reach, err := security.Others(path)
		if err != nil || !reach.Write {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		finding := security.Finding{Key: filepath.ToSlash(rel), Severity: security.High, Title: "Others can modify script " + rel,
			About: reach.Subject() + " can modify " + path + ", which scheduled jobs and webhooks execute unattended as your user.",
			Fix:   "Restrict write access on " + path + " to your user.", Repairs: "Restricts write access on " + path + " to your user."}
		if entry.IsDir() {
			finding.Title = "Others can modify scripts directory " + rel
			if rel == "." {
				finding.Key, finding.Title = "folder", "Others can modify the scripts directory"
			}
			finding.About = reach.Subject() + " can add or modify scripts in " + path + ", which scheduled jobs and webhooks execute " +
				"unattended as your user."
		}
		if closed {
			finding.Severity = security.Low
			finding.About += " The parent directories currently block them."
		}
		finding.Repair = func(context.Context) (string, error) {
			if err := security.Unwritable(path); err != nil {
				return "", err
			}
			return "Only your user can modify " + path + " now.", nil
		}
		out = append(out, finding)
		return nil
	})
	return out, err
}
