package lsp

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The language servers installed for the profile, fetched again on any computer
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "lsp", Kind: backup.Never}}
}
