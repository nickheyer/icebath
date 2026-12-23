package modal

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns Modal snapshot state files included in profile backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "modal_snapshots.json", Kind: backup.State, Title: "Sandbox images"}}
}
