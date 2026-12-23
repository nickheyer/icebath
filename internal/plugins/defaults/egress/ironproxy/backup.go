package ironproxy

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns the profile proxy directory included in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "proxy", Kind: backup.Secret, Title: "Egress proxy"}}
}
