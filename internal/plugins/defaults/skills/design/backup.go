package design

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The files of the design packs every profile shares, written again from icebath itself whenever they are missing, so never backed up
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: payload.Cache, Shared: true, Kind: backup.Never, Title: "Design skill packs"}}
}
