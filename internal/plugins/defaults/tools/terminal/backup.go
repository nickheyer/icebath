package terminal

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the shells of the profile's sessions printed, kept with each session
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "sessions", Title: "Shell output of sessions"}}
}
