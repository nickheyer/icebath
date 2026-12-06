package camofox

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The cookies and sign-ins of the Camofox browser of the profile, which no backup carries off
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "browser_auth", Kind: backup.Never}}
}
