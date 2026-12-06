package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The meetings of the profile, their transcripts and summaries and the state of the pipeline, kept as data. The lock of the icebath that
// runs them never
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "teams_pipeline/state.json", Kind: backup.Data, Title: "Teams meetings"},
		{Path: "teams_pipeline/meetings", Kind: backup.Data, Title: "Teams meetings"},
		{Path: "teams_pipeline/state.json.lock", Kind: backup.Never},
		{Path: "teams_pipeline/run.lock", Kind: backup.Never},
	}
}
