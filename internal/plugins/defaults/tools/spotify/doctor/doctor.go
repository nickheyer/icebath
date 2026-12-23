package doctor

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	accounts *account.Accounts
}

func Register(registry *doctor.Registry, accounts *account.Accounts) {
	registry.Register(checks{accounts: accounts})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "spotify.signin", Title: "Spotify", Area: doctor.AreaTools, Order: 60, Run: c.signin},
		{Name: "spotify.answer", Title: "Spotify answers", Area: doctor.AreaTools, Order: 61, Reach: doctor.Online, Run: c.answer},
	}
}

// Verifies the profile's Spotify sign-in configuration and token state
func (c checks) signin(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	signin, found, err := c.accounts.Kept(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Spotify sign-in can't be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Sign in to Spotify again with /spotify signin to rewrite credentials."}}, nil
	}
	clientSet := strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) != ""
	if !found {
		if !clientSet {
			return nil, nil
		}
		if why := account.Unusable(cfg.GetString(spotifyconfig.Redirect)); why != "" {
			return []doctor.Finding{{Status: doctor.Warn, Text: "Spotify refuses the redirect address",
				Detail: cfg.GetString(spotifyconfig.Redirect), Fix: why, Key: "redirect"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Note, Text: "A Spotify Client ID is set, but the profile is not signed in",
			Fix: "Sign in to Spotify with /spotify signin so the agent can use it.", Key: "signed_out"}}, nil
	}
	var out []doctor.Finding
	switch {
	case signin.Refused != "":
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Spotify stopped accepting the profile's sign-in", Detail: signin.Refused,
			Fix: "Sign in to Spotify again with /spotify signin.", Key: "refused"})
	case signin.Refresh == "" && time.Now().After(signin.Expires):
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The Spotify sign-in expired and can't renew",
			Fix: "Sign in to Spotify again with /spotify signin.", Key: "expired"})
	case signin.Refresh == "":
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The Spotify sign-in cannot auto-renew and will expire with its access token",
			Detail: account.Expiry(signin), Fix: "Sign in to Spotify again with /spotify signin to obtain a refresh token.", Key: "no_refresh"})
	}
	if missing := account.Missing(signin); len(missing) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The Spotify sign-in is missing permissions required by the tools",
			Detail: strings.Join(missing, ", "), Fix: "Sign in to Spotify again with /spotify signin to grant them, and check " + spotifyconfig.Scopes + ".",
			Key: "scopes"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Signed in to Spotify as " + strs.Filled(signin.Who(), "an unnamed account")})
	}
	return out, nil
}

// Verifies that the Spotify token works against GET /me
func (c checks) answer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if _, ok := c.accounts.Glance(cfg); !ok {
		return nil, nil
	}
	var who struct {
		ID string `json:"id"`
	}
	err := c.accounts.Get(ctx, cfg, account.Call{Path: "/me"}, &who)
	if err == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "Spotify accepted the sign-in and responded"}}, nil
	}
	if failure, ok := errors.AsType[*account.Failure](err); ok {
		finding := doctor.Finding{Status: doctor.Fail, Text: "Spotify rejected the profile's sign-in", Detail: failure.Detail, Fix: failure.Message,
			Key: "refused"}
		switch failure.Outcome {
		case account.Limited, account.Unreached:
			finding.Status, finding.Text, finding.Key = doctor.Warn, "Spotify did not respond in time", "unreached"
		case account.Refusal:
			finding.Fix += " Spotify requires Premium for the Client ID app owner's account, and only allows accounts " +
				"added under the app's User Management."
		}
		return []doctor.Finding{finding}, nil
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Spotify sign-in no longer renews", Detail: failure.Message,
			Fix: "Sign in to Spotify again with /spotify signin.", Key: "renewal"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Could not query Spotify", Detail: doctor.Said(err),
		Fix: "Check the profile's internet connection or proxy.", Key: "unreached"}}, nil
}
