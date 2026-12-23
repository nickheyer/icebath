package design

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps marks the shared design pack cache as excluded from backups since it is rewritten from embedded data.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: payload.Cache, Shared: true, Kind: backup.Never, Title: "Design skill packs"}}
}
