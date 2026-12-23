package webhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps registers webhook secrets for backup while excluding local listener state.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "webhooks", Kind: backup.Secret, Title: "Webhooks"},
		{Path: "webhooks", Shared: true, Kind: backup.Never},
	}
}
