package vercel

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps lists the snapshot mapping file for profile backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "vercel_sandbox_snapshots.json", Kind: backup.State, Title: "Sandbox images"}}
}
