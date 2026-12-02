package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The record of the trees sessions of the profile work in, and the untracked files of trees pruned, kept to bring back
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "worktrees.json", Kind: backup.State, Title: "Worktrees"},
		{Path: "archive/worktree-prune", Title: "Files of pruned worktrees"},
	}
}
