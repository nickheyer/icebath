package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"runtime"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// Whether others can change the scripts that scheduled jobs and webhooks run, which then run their code as the user with nobody watching
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "runner.scripts", Title: "Automation scripts", Run: scripts},
		{Name: "runner.ledger", Title: "Run ledger", Run: ledger}}
}

// Whether others can read the ledger of the profile's runs, which holds the results waiting to be delivered and what each attempt was of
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

// The scripts folder of the profile and every file in it that others can change: a scheduled job or a webhook runs what such a file holds
// next time, as the user. Where a folder above shuts others out, as it does on Linux and macOS, it is told as hygiene alone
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
		finding := security.Finding{Key: filepath.ToSlash(rel), Severity: security.High, Title: "Others can change the script " + rel,
			About: reach.Subject() + " may change " + path + ", which scheduled jobs and webhooks run as you with nobody watching.",
			Fix:   "Let only you change " + path + ".", Repairs: "Takes the right to change " + path + " away from everyone but you."}
		if entry.IsDir() {
			finding.Title = "Others can change the folder " + rel + " of the scripts"
			if rel == "." {
				finding.Key, finding.Title = "folder", "Others can change the scripts folder"
			}
			finding.About = reach.Subject() + " may add and change scripts in " + path + ", which scheduled jobs and webhooks run as you " +
				"with nobody watching."
		}
		if closed {
			finding.Severity = security.Low
			finding.About += " The parent folders currently block them."
		}
		finding.Repair = func(context.Context) (string, error) {
			if err := security.Unwritable(path); err != nil {
				return "", err
			}
			return "Only you may change " + path + " now.", nil
		}
		out = append(out, finding)
		return nil
	})
	return out, err
}
