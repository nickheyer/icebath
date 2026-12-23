package backup

import (
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps registers trajectory data and compression job state files for backup.
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	root, dir := trajectories.Folder(cfg), cfg.ProfileDir(cfg.Profile())
	base := filepath.ToSlash(root)
	if fsx.Within(root, dir) {
		rel, _ := filepath.Rel(dir, root)
		base = filepath.ToSlash(rel)
	}
	return []backup.Kept{
		{Path: base, Title: "Trajectories"},
		{Path: base + "/jobs/*/job.json", Kind: backup.State},
		{Path: base + "/jobs/*/done.jsonl", Kind: backup.State},
		{Path: base + "/jobs/*/job.lock", Kind: backup.Never},
	}
}
