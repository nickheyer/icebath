package auxiliary

import (
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// live returns the route with the credential the session holds on it now, for a route on the session's main provider and address: Main
// is the route a step was built with, and a renewal or a rotation since then left its key behind, which a provider that revoked it
// refuses. The credential is read as kept, renewing nothing. A route on another provider or address, and one whose credential can't be
// read now, is returned as it is. A route that moved to another account leaves the keeper of its old account behind, since that keeper
// recovers a refusal of the old account's key
func (c *Client) live(route provider.Route) provider.Route {
	if c.Credentials == nil || c.Providers == nil || route.Provider == "" || route.Provider != c.Main.Provider || route.BaseURL != c.Main.BaseURL {
		return route
	}
	instance, ok := c.Providers.Instance(c.Config, route.Provider)
	if !ok {
		return route
	}
	viewed, err := c.Credentials.View(instance, route.Model, c.Seat.AccountOn(instance.ID), nil)
	if err != nil {
		return route
	}
	now := viewed.Route
	switch {
	case now.Account != route.Account:
		route.Keeper = nil
	case route.Token != nil || now.APIKey == route.APIKey && now.BaseURL == route.BaseURL:
		// The same account with the same key, or a key minted for each request, which is live already
		return route
	}
	route.APIKey, route.Account, route.Auth, route.Headers, route.Sign, route.Token = now.APIKey, now.Account, now.Auth, now.Headers, now.Sign,
		now.Token
	route.BaseURL, route.Address, route.Region, route.Endpoint, route.Project, route.Identity = now.BaseURL, now.Address, now.Region,
		now.Endpoint, now.Project, now.Identity
	route.Mode = now.Mode
	return route
}
