package langfuse

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps excludes the unsent Langfuse trace spool so backups do not re-export old traces on restore.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "langfuse", Kind: backup.Never}}
}
