package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The snapshots of the files sessions of the profile changed, which /rollback goes back to
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "checkpoints", Title: "File checkpoints"}}
}
