package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Oversized hook output files are transient and excluded from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "hook_outputs", Kind: backup.Never}}
}
