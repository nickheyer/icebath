package relay

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps registers the relay clients file as a secret and excludes the listener lock file from backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: relayconfig.Folder + "/" + relayconfig.ClientsName, Kind: backup.Secret, Title: "Relay clients"},
		{Path: relayconfig.Folder + "/listen.lock", Kind: backup.Never},
	}
}
