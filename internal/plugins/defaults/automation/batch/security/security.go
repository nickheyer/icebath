package security

import (
	"context"
	"io/fs"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// Who can read what the batches of a profile keep: every prompt of their datasets, every reply of the agent and every result of its tools
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "batch.readable", Title: "Who can read the batches", Run: readable}}
}

// Whether people other than its owner may read or change the folder of the batches or anything in it: the trajectories hold everything the
// agent saw and did in every row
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
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " the batches of the profile",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", where the batches keep every prompt they ran, every reply of " +
			"the agent and every result of its tools.",
		Fix:     "Make the folder of the batches yours alone, or choose a Folder of your own in the settings of Batches.",
		Repairs: "Makes the folder of the batches and everything in it yours alone.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "The batches are yours alone now.", nil
		}}}, nil
}
