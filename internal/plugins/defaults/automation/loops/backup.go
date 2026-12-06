package loops

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The loops and heartbeats of the profile's sessions, read again whenever their file changes
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "loops", Kind: backup.State, Title: "Loops"}}
}
