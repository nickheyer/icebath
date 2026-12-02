package uninstall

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

func Register(registry *uninstall.Registry, accounts *account.Accounts) {
	registry.Register(left{accounts: accounts})
}

// The access each signed in profile gave the Spotify app of its Client ID, which Spotify keeps after the sign-in goes with the profile's
// folder, until the person takes it back on the page of their account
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
		out = append(out, uninstall.Leftover{Title: "Access given to the Spotify app",
			Where: "Spotify account " + strs.Filled(signin.Who(), signin.ClientID), Part: uninstall.Data, Profile: name,
			Kept: "Spotify keeps the access you gave the app until you take it back at " + spotifyconfig.Apps + ", so remove the app there " +
				"once icebath is gone."})
	}
	return out
}
