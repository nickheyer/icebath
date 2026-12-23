package auxiliary

import (
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// live refreshes credentials on routes targeting the session's main provider and URL in case
// a token was rotated since the turn started. Other routes or unreadable credentials are returned unchanged.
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
		// Same account with unchanged key, or per-request token already refreshed dynamically.
		return route
	}
	route.APIKey, route.Account, route.Auth, route.Headers, route.Sign, route.Token = now.APIKey, now.Account, now.Auth, now.Headers, now.Sign,
		now.Token
	route.BaseURL, route.Address, route.Region, route.Endpoint, route.Project, route.Identity = now.BaseURL, now.Address, now.Region,
		now.Endpoint, now.Project, now.Identity
	route.Mode = now.Mode
	return route
}
