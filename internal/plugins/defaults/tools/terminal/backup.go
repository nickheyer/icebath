package terminal

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Backs up saved session shell output directories
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "sessions", Title: "Shell output of sessions"}}
}
