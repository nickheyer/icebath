package codexappserver

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps reports the Codex app state files backed up with the user profile.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: codexappconfig.Kept, Kind: backup.State}}
}
