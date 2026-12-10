package byterover

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps returns the profile's ByteRover state directory for backup.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "byterover", Kind: backup.State, Title: "ByteRover memory"}}
}
