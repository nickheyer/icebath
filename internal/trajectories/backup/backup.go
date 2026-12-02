package backup

import (
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The trajectories of the profile and what its compressions wrote, which a backup may leave out, and the record of each compression with
// the trajectories it finished, which every backup holds so one cut short goes on where it was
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
