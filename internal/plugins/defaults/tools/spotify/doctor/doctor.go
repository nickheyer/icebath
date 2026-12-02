package doctor

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Whether the Spotify sign-in of the profile can work: what a sign-in needs, a sign-in Spotify stopped renewing or that can't renew, the
// permissions the tools use that it lacks. Nothing to say for a profile that never set Spotify up
func (c checks) signin(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	signin, found, err := c.accounts.Kept(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Spotify sign-in can't be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Sign in to Spotify again in /spotify, which writes it anew."}}, nil
	}
	clientSet := strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) != ""
	if !found {
		if !clientSet {
			return nil, nil
		}
		if why := account.Unusable(cfg.GetString(spotifyconfig.Redirect)); why != "" {
			return []doctor.Finding{{Status: doctor.Warn, Text: "The redirect address of Spotify is one Spotify refuses",
				Detail: cfg.GetString(spotifyconfig.Redirect), Fix: why, Key: "redirect"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Note, Text: "A Client ID of Spotify is set, but the profile is not signed in",
			Fix: "Sign in to Spotify in /spotify so the agent can use it.", Key: "signed_out"}}, nil
	}
	var out []doctor.Finding
	switch {
	case signin.Refused != "":
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Spotify stopped taking the sign-in of the profile", Detail: signin.Refused,
			Fix: "Sign in to Spotify again in /spotify.", Key: "refused"})
	case signin.Refresh == "" && time.Now().After(signin.Expires):
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The Spotify sign-in expired and can't renew",
			Fix: "Sign in to Spotify again in /spotify.", Key: "expired"})
	case signin.Refresh == "":
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The Spotify sign-in can't renew, so it ends when its access token does",
			Detail: account.Expiry(signin), Fix: "Sign in to Spotify again in /spotify for a sign-in that renews.", Key: "no_refresh"})
	}
	if missing := account.Missing(signin); len(missing) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The Spotify sign-in lacks permissions the tools use",
			Detail: strings.Join(missing, ", "), Fix: "Sign in to Spotify again in /spotify, which asks for them; check Permissions asked too.",
			Key: "scopes"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Signed in to Spotify as " + strs.Filled(signin.Who(), "an account that gave no name")})
	}
	return out, nil
}

// Whether the sign-in renews and Spotify answers GET /me with it, which a revoked access, an account that may not use the app or an app
// whose owner has no Premium fail
func (c checks) answer(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if _, ok := c.accounts.Glance(cfg); !ok {
		return nil, nil
	}
	var who struct {
		ID string `json:"id"`
	}
	err := c.accounts.Get(ctx, cfg, account.Call{Path: "/me"}, &who)
	if err == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "Spotify takes the sign-in and answers"}}, nil
	}
	if failure, ok := errors.AsType[*account.Failure](err); ok {
		finding := doctor.Finding{Status: doctor.Fail, Text: "Spotify refuses the sign-in of the profile", Detail: failure.Detail, Fix: failure.Message,
			Key: "refused"}
		switch failure.Outcome {
		case account.Limited, account.Unreached:
			finding.Status, finding.Text, finding.Key = doctor.Warn, "Spotify could not answer just now", "unreached"
		case account.Refusal:
			finding.Fix += " Spotify asks the account that made the app of the Client ID to have Premium, and lets in only the accounts " +
				"added under User Management of the app."
		}
		return []doctor.Finding{finding}, nil
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Spotify sign-in no longer renews", Detail: failure.Message,
			Fix: "Sign in to Spotify again in /spotify.", Key: "renewal"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Spotify could not be asked", Detail: doctor.Said(err),
		Fix: "Check the internet connection or proxy of the profile.", Key: "unreached"}}, nil
}
