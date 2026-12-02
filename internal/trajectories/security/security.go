package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/web"
)

type checks struct{}

// Who can read the trajectories of a profile, which hold everything the agent saw and did, and the datasets they and the traces of its
// sessions went to that anyone can read
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "trajectories.readable", Title: "Who can read the trajectories", Run: readable},
		{Name: "trajectories.upload", Title: "Trajectories anyone can read", Online: true, Run: public},
	}
}

// Whether people other than its owner may read or change the folder of the trajectories or anything in it
func readable(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := trajectories.Folder(cfg)
	var open []string
	var reach security.Reach
	filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if found, err := security.Others(path); err == nil && found.Open() {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, path)
		}
		return nil
	})
	if len(open) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " the trajectories of the profile",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", where the trajectories keep every prompt, every reply of the " +
			"agent and every result of its tools.",
		Fix:     "Make the folder of the trajectories yours alone, or choose a Folder of your own under Trajectories in /settings.",
		Repairs: "Makes the folder of the trajectories and everything in it yours alone.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "The trajectories are yours alone now.", nil
		}}}, nil
}

// Datasets of the person's Hugging Face account that the trajectories and the traces of the profile's sessions went to and anyone can read
func public(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	folder := export.Exports(cfg.ProfileDir(cfg.Profile()))
	seen := map[string]bool{}
	var out []security.Finding
	for _, upload := range export.Uploads(folder) {
		if !upload.Public || seen[upload.Repo] {
			continue
		}
		seen[upload.Repo] = true
		repo, endpoint := upload.Repo, upload.Endpoint
		out = append(out, security.Finding{Key: repo, Severity: security.Medium,
			Title: "Sessions of the profile went to the dataset " + repo + ", which anyone can read",
			About: "Its trajectories or traces hold what the agent was told and did, the secrets icebath knows masked, but the rest of what " +
				"its sessions saw, such as the files it read, is there for anyone to read.",
			Fix:     "Make the dataset private in its settings on Hugging Face, or remove what you did not mean to share.",
			Repairs: "Makes the dataset " + repo + " private, with the Hugging Face token of the profile.",
			Repair: func(ctx context.Context) (string, error) {
				ctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				if err := export.Private(ctx, web.Client(cfg, 0, true), folder, repo, export.Token(cfg.Getenv), endpoint); err != nil {
					return "", err
				}
				return "The dataset " + repo + " is private now.", nil
			}})
	}
	return out, nil
}
