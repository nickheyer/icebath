package camofox

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Exclude Camofox browser cookies and sign-ins from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "browser_auth", Kind: backup.Never}}
}
