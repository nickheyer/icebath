package spotify

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Spotify as profiles come and go: the sign-in lives in the profile's folder and goes or moves with it, and a sign-in running in a browser
// for a profile that goes, or moves to another name, is stopped, as its listener would keep it waiting for an answer nothing keeps
type registrant struct {
	accounts *account.Accounts
}

func registerProfile(registry *profile.Registry, accounts *account.Accounts) {
	registry.Register(registrant{accounts: accounts})
}

// Stops the sign-in running for the profile. Its sign-in goes with its folder
func (r registrant) Delete(name string) error {
	r.accounts.Stop(name)
	return nil
}

// Stops the sign-in running for the profile before its folder moves
func (r registrant) Stop(name string) error {
	r.accounts.Stop(name)
	return nil
}
