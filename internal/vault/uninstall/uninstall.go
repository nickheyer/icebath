package uninstall

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/vault"
)

type left struct {
	vault *vault.Vault
}

func Register(host *uninstall.Uninstall, va *vault.Vault) {
	host.Register(left{vault: va})
}

// Leftovers returns per-profile vault keychain entries that outlive profile directories.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profiles while checking for vault keychain entries")
		return []uninstall.Leftover{{Title: "Vault keychain keys", Part: uninstall.Data, Kept: "Failed to read profile list."}}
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
