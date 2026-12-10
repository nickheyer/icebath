package nemorelay

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps includes the profile's NeMo Relay plugins and configuration in backups while excluding transient temp files.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: nemorelayconfig.Folder, Kind: backup.State, Title: "NeMo Relay plugins"},
		{Path: nemorelayconfig.Folder + "/.*.icebath-*.toml", Kind: backup.Never}}
}
