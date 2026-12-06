package curator

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the curator keeps of its runs over the profile's skills
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "curator", Title: "Curator"}}
}
