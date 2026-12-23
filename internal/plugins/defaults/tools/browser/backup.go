package browser

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps excludes copied user browser profiles (containing cookies and sessions) from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "browser-profile", Kind: backup.Never}}
}
