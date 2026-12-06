package codexappserver

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the Codex app keeps of the profile: the index of the Codex threads its sessions were bound to, which finds the thread of a session
// deleted since in Codex's folder, kept with the sessions it speaks of. The threads themselves are Codex's, in Codex's own folder
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: codexappconfig.Kept, Kind: backup.State}}
}
