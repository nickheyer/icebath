package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the checkpoint directory for profile backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "checkpoints", Title: "File checkpoints"}}
}
