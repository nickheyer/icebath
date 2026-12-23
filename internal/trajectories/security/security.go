package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

type checks struct{}

// Register adds trajectory file permission and public dataset upload checks.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "trajectories.readable", Title: "Trajectory file permissions", Run: readable},
		{Name: "trajectories.upload", Title: "Public trajectory datasets", Online: true, Run: public},
	}
}

// readable checks whether other users can read or modify the trajectories folder or its contents.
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
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " profile trajectories",
		About:   reach.Subject() + " can " + reach.Said() + " " + open[0] + ", which stores prompts, agent replies, and tool results.",
		Fix:     "Restrict the trajectories folder to your user, or set a private Folder under Trajectories in /settings.",
		Repairs: "Makes the trajectories folder and its contents readable only by you.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "Restricted trajectories to owner-only access.", nil
		}}}, nil
}

// public flags public Hugging Face datasets that received profile trajectories or traces.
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
			Title: "Profile sessions were uploaded to public dataset " + repo,
			About: "Uploaded trajectories or traces contain agent prompts and actions. Known secrets are masked, but other session " +
				"content (such as read files) is public.",
			Fix:     "Make the dataset private in Hugging Face settings, or delete data you did not intend to share.",
			Repairs: "Makes dataset " + repo + " private using the profile's Hugging Face token.",
			Repair: func(ctx context.Context) (string, error) {
				ctx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				if err := export.Private(ctx, web.Client(cfg, 0, true), folder, repo, export.Token(cfg.Getenv), endpoint); err != nil {
					return "", err
				}
				return "Dataset " + repo + " is now private.", nil
			}})
	}
	return out, nil
}
