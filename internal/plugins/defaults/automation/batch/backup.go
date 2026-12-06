package batch

import (
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The batches of the profile: their trajectories, batch files and logs, which a backup may leave out, and what each batch needs to go on
// where it was, which every backup holds
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	root, dir := server.Folder(cfg), cfg.ProfileDir(cfg.Profile())
	base := filepath.ToSlash(root)
	if fsx.Within(root, dir) {
		rel, _ := filepath.Rel(dir, root)
		base = filepath.ToSlash(rel)
	}
	return []backup.Kept{
		{Path: base, Title: "Batches"},
		{Path: base + "/*/batch.json", Kind: backup.State},
		{Path: base + "/*/checkpoint.json", Kind: backup.State},
		{Path: base + "/*/rows.jsonl", Kind: backup.State},
		{Path: base + "/*/batch.lock", Kind: backup.Never},
	}
}
