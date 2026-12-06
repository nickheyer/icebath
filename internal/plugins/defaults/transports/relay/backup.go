package relay

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the relay keeps of the profile: its clients, each key kept as its hash beside what the client used, which decide who may use the
// profile's sign-ins, so they go only where keys go. And the lock of its listener, which no backup carries
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: relayconfig.Folder + "/" + relayconfig.ClientsName, Kind: backup.Secret, Title: "Clients of the relay"},
		{Path: relayconfig.Folder + "/listen.lock", Kind: backup.Never},
	}
}
