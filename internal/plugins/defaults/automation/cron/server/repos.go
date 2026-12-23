package server

import (
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// JobRepos is the worktrees registrant that adds the repositories holding scheduled jobs' working folders to periodic worktree upkeep,
// so worktrees that job runs leave behind are pruned like those of registered repositories.
type JobRepos struct{}

// Hooks returns the hook listing the profile's job repositories.
func (j JobRepos) Hooks() worktrees.Hooks {
	return worktrees.Hooks{Repos: j.repos}
}

// repos returns the distinct repository roots of the working folders of cfg's jobs. A folder that is missing or not inside a repository
// is skipped.
func (j JobRepos) repos(ctx context.Context, cfg *config.Config) []string {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read jobs to list their repositories for worktree upkeep")
		return nil
	}
	var folders, roots []string
	for _, job := range jobs {
		dir := fsx.ExpandHome(strings.TrimSpace(job.Workdir))
		if dir == "" || slices.Contains(folders, dir) || !fsx.IsDir(dir) {
			continue
		}
		folders = append(folders, dir)
		if root := git.Root(ctx, dir, nil); root != "" && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	return roots
}
