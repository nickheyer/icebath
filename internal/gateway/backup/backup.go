package backup

import (
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type kept struct {
	config  *config.Config
	gateway *gateway.Gateway
}

func Register(host *backup.Backup, cfg *config.Config, gw *gateway.Gateway) {
	host.Register(kept{config: cfg, gateway: gw})
}

// Keeps returns per-profile and shared chat app state/account credential directories.
// Both are marked Secret so they are only included in local or encrypted backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "gateway", Kind: backup.Secret, Title: "Chat app links"},
		{Path: "gateway", Shared: true, Kind: backup.Secret, Title: "Chat app accounts"},
	}
}

// Release is a no-op because profile processes are already stopped before restore or rename.
func (kept) Release(backup.Scope) error {
	return nil
}

// Restored stops active gateway connections for restored profiles so they reconnect using the restored credentials.
func (k kept) Restored(scope backup.Scope) error {
	names := scope.Profiles
	if scope.Shared {
		all, err := profile.Names(k.config)
		if err != nil {
			return err
		}
		names = all
	}
	for _, name := range names {
		if err := k.gateway.Stop(name); err != nil {
			log.Warn().Str("profile", name).Err(err).Msg("Failed to stop chat apps for reconnect after restore")
		}
	}
	return nil
}
