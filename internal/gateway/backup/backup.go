package backup

import (
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type kept struct {
	config  *config.Config
	gateway *gateway.Gateway
}

func Register(host *backup.Backup, cfg *config.Config, gw *gateway.Gateway) {
	host.Register(kept{config: cfg, gateway: gw})
}

// What the chat apps of the profile keep of their connections, such as the session of a WhatsApp link, and the accounts of the chat apps
// every profile shares: credentials, which a backup that stays on this computer holds and an archive only with keys and passwords
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "gateway", Kind: backup.Secret, Title: "Chat app links"},
		{Path: "gateway", Shared: true, Kind: backup.Secret, Title: "Chat app accounts"},
	}
}

// Nothing to let go of here: what runs for the profiles was stopped before the restore, as before a rename
func (kept) Release(backup.Scope) error {
	return nil
}

// The connections the chat apps of the profiles keep are dropped, every profile's when what they share was restored, so each connects
// again from the files restored, as the gateway takes a profile up again on its own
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
			log.Warn().Str("profile", name).Err(err).Msg("The chat apps of a profile could not be stopped to connect again after a restore")
		}
	}
	return nil
}
