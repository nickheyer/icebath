package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	accounts *account.Accounts
}

// Registers security checks for Spotify credential file permissions and granted scopes
func Register(registry *security.Registry, accounts *account.Accounts) {
	registry.Register(checks{accounts: accounts})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "spotify.signin", Title: "Who can read the Spotify sign-in", Run: readable},
		{Name: "spotify.scopes", Title: "Spotify sign-in permissions", Run: c.scopes},
	}
}

// Reports overly permissive file permissions on the profile's Spotify directory or credential file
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
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " the profile's Spotify sign-in",
		About: reach.Subject() + " can " + reach.Said() + " " + open[0] + ", exposing tokens that control playback, playlists, and library " +
			"from any computer until revoked.",
		Fix:     "Make the profile's Spotify folder private, or sign out with /spotify signout and revoke the access at spotify.com/account/apps.",
		Repairs: "Makes the profile's Spotify folder and credentials private.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "The Spotify sign-in is now private.", nil
		}}}, nil
}

// Reports OAuth scopes granted beyond what icebath's Spotify tools require
func (c checks) scopes(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	signin, found, err := c.accounts.Kept(cfg)
	if err != nil || !found {
		return nil, err
	}
	beyond := account.Beyond(signin)
	if len(beyond) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Spotify sign-in has extra permissions",
		About: "Includes " + strings.Join(beyond, ", ") + ", which icebath's tools do not use.",
		Fix:   "Remove those scopes from " + spotifyconfig.Scopes + ", then sign in again with /spotify signin."}}, nil
}
