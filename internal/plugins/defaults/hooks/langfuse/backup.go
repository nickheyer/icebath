package langfuse

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The traces Langfuse did not take by the last stop, kept to be sent once: restored on another computer they would go out again
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "langfuse", Kind: backup.Never}}
}
