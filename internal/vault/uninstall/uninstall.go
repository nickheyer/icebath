package uninstall

import (
	"context"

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

// The keys the vaults of the profiles keep in the keychain of this computer, which outlive the folders of the profiles: each goes with the
// data of its profile
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return []uninstall.Leftover{{Title: "Keys of the vaults in the keychain", Where: "The keychain of this computer", Part: uninstall.Data,
			Kept: "The profiles could not be listed, so their vaults could not be looked at: " + err.Error() + "."}}
	}
	var out []uninstall.Leftover
	for _, name := range names {
		account := l.vault.KeychainEntry(name)
		if account == "" {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Key of the vault in the keychain", Where: account, Part: uninstall.Data,
			Profile: name, Remove: func(context.Context) error { return l.vault.ForgetKey(name) }})
	}
	return out
}
