package browser

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The copies of the user's own browser profiles the browser tools drive, with their cookies and sign-ins, which no backup carries off
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "browser-profile", Kind: backup.Never}}
}
