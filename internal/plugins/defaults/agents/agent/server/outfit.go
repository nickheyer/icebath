package server

import (
	"cmp"
	"context"
	"net/url"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Outfit implements gateway.Outfitter: what session's next reply runs on, for the notice a chat gets when an automatic reset started
// a new session. The route is resolved as the next turn resolves it (a model picked for the session, the chat's own model, then the
// profile's) but read-only: no sign-in is refreshed and no fallback is recorded. It reports false for a session it cannot read or a
// route that names no model.
func (c Chats) Outfit(ctx context.Context, session string) (gateway.Outfit, bool) {
	a := c.Agent
	r := a.here(session)
	if r == nil {
		store, err := a.store()
		if err != nil {
			return gateway.Outfit{}, false
		}
		stored, err := store.Get(ctx, session)
		if err != nil {
			return gateway.Outfit{}, false
		}
		r = a.detached(stored)
	}
	settings, read := a.settings(r), a.viewing(r)
	_, route, err := a.currentBy(r, read)
	if err != nil {
		return gateway.Outfit{}, false
	}
	out := gateway.Outfit{}
	// A session whose replies a mixture writes runs every step on the mixture's acting model, which is the one worth naming.
	if name := a.mixtureOf(r); name != "" {
		out.Mixture = name
		if acting, ok := a.actingRoute(r, name, read); ok && r.stands() == "" {
			route = acting
		}
	}
	if route.Model == "" {
		return gateway.Outfit{}, false
	}
	out.Model, out.Provider = route.Model, a.providerTitle(settings, route.Provider)
	if host := a.models.Host(); host != nil {
		window, assumed := host.Window(ctx, settings, route)
		out.Window = int64(window)
		switch set, pinned := host.WindowSet(settings, route); {
		case pinned && set == window:
			out.Known = gateway.WindowSet
		case assumed:
			out.Known = gateway.WindowAssumed
		default:
			out.Known = gateway.WindowDetected
		}
	}
	out.Endpoint = ownMachine(route.BaseURL)
	return out, true
}

// actingRoute resolves, read-only, the route of the acting model of the mixture named name under r's settings. It reports false for
// a mixture that is gone, has no acting model, or whose acting model cannot be routed.
func (a *Agent) actingRoute(r *run, name string, read routing) (provider.Route, bool) {
	settings := a.settings(r)
	m, ok := mixtureNamed(settings, name)
	if !ok || m.model == "" {
		return provider.Route{}, false
	}
	id, model := m.provider, m.model
	if split, bare := a.resolver().Split(settings, model); split != "" && id == "" {
		id, model = split, bare
	}
	_, route, err := a.routeForBy(settings, cmp.Or(id, settings.GetString(agentconfig.Provider)), model, read)
	if err != nil || route.Model == "" {
		return provider.Route{}, false
	}
	return route, true
}

// ownMachine returns base, without any sign-in it carries, when it addresses this machine: localhost, a loopback address or the
// unspecified address. It is empty for any other address.
func ownMachine(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return ""
	}
	host := parsed.Hostname()
	if !httpx.Loopback(host) && host != "0.0.0.0" && host != "::" {
		return ""
	}
	parsed.User = nil
	return parsed.String()
}
