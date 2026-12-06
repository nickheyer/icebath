package webhooks

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The webhooks of the profile, each with the secret its service signs events with, and the record of the one icebath that listens, which
// belongs to it alone
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "webhooks", Kind: backup.Secret, Title: "Webhooks"},
		{Path: "webhooks", Shared: true, Kind: backup.Never},
	}
}
