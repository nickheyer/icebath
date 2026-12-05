package uninstall

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/vault"
)

type left struct {
	vault *vault.Vault
}

func Register(host *uninstall.Uninstall, va *vault.Vault) {
	host.Register(left{vault: va})
}

// Leftovers returns the key each profile's vault stores in this computer's keychain, which outlives the profile folder. Each is removed
// with its profile's data.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("The profiles could not be listed to find their vault keys for an uninstall")
		return []uninstall.Leftover{{Title: "Vault keychain keys", Part: uninstall.Data, Kept: "The profile list could not be read."}}
	}
	var out []uninstall.Leftover
	for _, name := range names {
		account := l.vault.KeychainEntry(name)
		if account == "" {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Vault keychain key", Where: account, Part: uninstall.Data, Profile: name,
			Remove: func(context.Context) error { return l.vault.ForgetKey(name) }})
	}
	return out
}
