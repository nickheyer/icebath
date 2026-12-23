package spotify

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Cancels any active Spotify sign-in flow when a profile is deleted or renamed
type registrant struct {
	accounts *account.Accounts
}

func registerProfile(registry *profile.Registry, accounts *account.Accounts) {
	registry.Register(registrant{accounts: accounts})
}

// Stops any active sign-in flow for the deleted profile
func (r registrant) Delete(name string) error {
	r.accounts.Stop(name)
	return nil
}

// Stops any active sign-in flow before the profile folder is moved
func (r registrant) Stop(name string) error {
	r.accounts.Stop(name)
	return nil
}
