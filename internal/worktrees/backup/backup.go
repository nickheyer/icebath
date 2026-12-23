package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile worktree state and pruned untracked archives to back up.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "worktrees.json", Kind: backup.State, Title: "Worktrees"},
		{Path: "archive/worktree-prune", Title: "Pruned worktree files"},
	}
}
