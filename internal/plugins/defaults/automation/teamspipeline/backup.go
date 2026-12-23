package teamspipeline

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns the profile's Teams meeting data for backup, excluding lock files.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "teams_pipeline/state.json", Kind: backup.Data, Title: "Teams meetings"},
		{Path: "teams_pipeline/meetings", Kind: backup.Data, Title: "Teams meetings"},
		{Path: "teams_pipeline/state.json.lock", Kind: backup.Never},
		{Path: "teams_pipeline/run.lock", Kind: backup.Never},
	}
}
