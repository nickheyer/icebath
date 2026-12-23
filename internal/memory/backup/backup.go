package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile memory directory to include in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "memories", Kind: backup.State, Title: "Memory"}}
}
