package config

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: toolsconfig.Key,
		Title:  "Worktrees",
		About:  "Separate Git worktrees for sessions",
		Order:  60,
		Settings: []config.Setting{
			{Key: Own, Title: "Own worktree", About: "Start each new session in a separate Git worktree unless the client chooses otherwise.",
				Default: false},
			{Key: Sync, Title: "Fetch upstream", About: "Fetch the upstream branch before creating a worktree.",
				Help: "Disable to branch from local HEAD.", Default: true},
			{Key: ArchiveDirty, Title: "Archive changes", About: "Archive uncommitted changes and unpushed commits before removing an idle worktree.",
				Help: "Restore archived work with /worktree.", Default: true},
			{Key: ArchiveRetention, Title: "Archive retention", About: "How long to keep archives of removed worktrees.", Default: 30 * 24 * time.Hour,
				Unit: 24 * time.Hour, Empty: true, Min: config.Bound(0)},
			{Key: ArchiveMaxFile, Title: "Archive file limit", About: "Maximum untracked file size to include in an archive.",
				Help: "Worktrees containing larger files are kept.", Default: 50, Empty: true, Counts: "MB", Least: config.Num(1),
				Advanced: true},
			{Key: MaxTotal, Title: "Disk limit", About: "Total worktree storage limit before the oldest idle worktrees are archived and removed.",
				Default: 0, Empty: true, Counts: "GB", Least: config.Num(1), Advanced: true},
		},
	}})
}
