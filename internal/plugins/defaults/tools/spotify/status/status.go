package status

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	accounts *account.Accounts
}

func Register(registry *status.Registry, accounts *account.Accounts) {
	registry.Register(report{accounts: accounts})
}

// The Spotify account of the profile among the tools: who is signed in and whether the sign-in renews at every depth; the permissions it
// holds, the Client ID and the redirect address in the full report. Nothing for a profile that never set Spotify up
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	signin, found, err := r.accounts.Kept(cfg)
	row := status.Row{Label: "Spotify"}
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
	case !found && strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) == "":
		return nil
	case !found:
		row.Value, row.Mark = "Not signed in", status.Off
	case signin.Refused != "":
		row.Value, row.Mark, row.Notes = "Signed out by Spotify", status.Bad, []string{strs.Full(signin.Refused), "Sign in again in /spotify."}
	case !signin.Usable():
		row.Value, row.Mark, row.Notes = "Expired", status.Bad, []string{"Sign in again in /spotify."}
	default:
		row.Value, row.Mark = "Signed in as "+strs.Filled(signin.Who(), "an account that gave no name"), status.Good
		if missing := account.Missing(signin); len(missing) > 0 {
			row.Mark = status.Warn
			row.Notes = append(row.Notes, "The sign-in lacks permissions the tools use: "+strings.Join(missing, ", ")+".")
		}
	}
	if ask.Depth != status.Brief {
		if found {
			row.Rows = append(row.Rows, status.Row{Label: "Permissions", Value: strs.Filled(strings.Join(signin.Scopes(), ", "), "None")})
			if expiry := account.Expiry(signin); expiry != "" {
				renews := "renews by itself"
				if signin.Refresh == "" {
					renews = "does not renew"
				}
				// Expiry says "in" and a span ahead of time, and "expired" alone after
				expires := "Expires " + expiry
				if !strings.HasPrefix(expiry, "in ") {
					expires = strs.Capital(expiry)
				}
				row.Rows = append(row.Rows, status.Row{Label: "Access token", Value: expires + ", " + renews})
			}
		}
		row.Rows = append(row.Rows, status.Row{Label: "Client ID", Value: strs.Filled(cfg.GetString(spotifyconfig.ClientID), "None")},
			status.Row{Label: "Redirect address", Value: cfg.GetString(spotifyconfig.Redirect)})
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
