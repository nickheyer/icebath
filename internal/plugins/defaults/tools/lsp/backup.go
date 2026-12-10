package lsp

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Installed language servers are excluded from backup and reinstalled on each host.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "lsp", Kind: backup.Never}}
}
