package security

import (
	"context"
	"io/fs"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register adds security checks for profile batch file permissions.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "batch.readable", Title: "Batch file permissions", Run: readable}}
}

// readable checks whether anyone besides the owner can read or modify the batch folder or its contents.
func readable(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := server.Folder(cfg)
	var open []string
	var reach security.Reach
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		found, err := security.Others(path)
		if err == nil && found.Open() {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, path)
		}
		return nil
	})
	if err != nil || len(open) == 0 {
		return nil, err
	}
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " this profile's batch files",
		About:   reach.Subject() + " can " + reach.Said() + " " + open[0] + ", which contains batch prompts, agent replies and tool results.",
		Fix:     "Restrict batch folder permissions to your user, or choose a private folder in Batches settings.",
		Repairs: "Restricts access to the batch folder and its contents to your user.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "Batch files are now accessible only to your user.", nil
		}}}, nil
}
