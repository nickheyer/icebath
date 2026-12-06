package spotify

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type left struct {
	accounts *account.Accounts
}

func registerUninstall(registry *uninstall.Registry, accounts *account.Accounts) {
	registry.Register(left{accounts: accounts})
}

// Leftovers returns the access each signed-in profile gave the Spotify app with its Client ID. Spotify keeps that access after the
// sign-in is removed with the profile folder, until the user revokes it on their Spotify account page.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		signin, found, err := l.accounts.Kept(cfg.In(name))
		if err != nil || !found {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Spotify app access", Where: strs.Filled(signin.Who(), signin.ClientID),
			Part: uninstall.Data, Profile: name, Kept: "Spotify keeps this access until you revoke it at " + spotifyconfig.Apps + "."})
	}
	return out
}
