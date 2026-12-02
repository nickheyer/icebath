package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	accounts *account.Accounts
}

// Who can take the Spotify sign-in of a profile, and what it lets icebath do beyond what its tools use
func Register(registry *security.Registry, accounts *account.Accounts) {
	registry.Register(checks{accounts: accounts})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "spotify.signin", Title: "Who can read the Spotify sign-in", Run: readable},
		{Name: "spotify.scopes", Title: "What the Spotify sign-in allows", Run: c.scopes},
	}
}

// Whether people other than its owner may read or change the sign-in or its folder: its tokens play, read and change the person's Spotify
// account, its playlists and library, from anywhere
func readable(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var open []string
	var reach security.Reach
	for _, path := range []string{account.Dir(cfg), account.Path(cfg)} {
		found, err := security.Others(path)
		if err != nil {
			return nil, err
		}
		if found.Open() {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, path)
		}
	}
	if len(open) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " the Spotify sign-in of the profile",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", whose tokens play music on the account and read and change its " +
			"playlists and library from any computer until Spotify takes them back.",
		Fix:     "Make the Spotify folder of the profile yours alone, or sign out in /spotify and take the access back at spotify.com/account/apps.",
		Repairs: "Makes the Spotify folder of the profile and the sign-in in it yours alone.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "The Spotify sign-in is yours alone now.", nil
		}}}, nil
}

// Whether the sign-in holds permissions beyond those icebath's Spotify tools use, such as ones added to Permissions asked
func (c checks) scopes(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	signin, found, err := c.accounts.Kept(cfg)
	if err != nil || !found {
		return nil, err
	}
	beyond := account.Beyond(signin)
	if len(beyond) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "The Spotify sign-in allows more than the Spotify tools use",
		About: "It holds " + strings.Join(beyond, ", ") + ", which no tool of icebath uses, so whoever gets its tokens may do more with the " +
			"account than icebath ever does.",
		Fix: "Take those out of Permissions asked in /spotify, then sign in to Spotify again there."}}, nil
}
