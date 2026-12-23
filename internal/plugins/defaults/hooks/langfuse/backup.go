package langfuse

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps excludes the unsent Langfuse trace spool so backups do not re-export old traces on restore.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "langfuse", Kind: backup.Never}}
}
