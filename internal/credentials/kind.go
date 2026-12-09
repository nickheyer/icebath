package credentials

import (
	"cmp"
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func hasRoute(route provider.Route) bool {
	return strings.TrimSpace(route.APIKey) != "" || route.Sign != nil || route.Token != nil
}

func hasAuth(credential Credential, spec provider.Spec, auth provider.AuthKind) bool {
	if strings.TrimSpace(credential.APIKey) == "" && credential.Sign == nil && credential.Token == nil {
		return false
	}
	return auth == "" || cmp.Or(credential.Auth, spec.Auth) == auth
}

func routeMatches(route provider.Route, spec provider.Spec, auth provider.AuthKind) bool {
	return hasRoute(route) && (auth == "" || cmp.Or(route.Auth, spec.Auth) == auth)
}

// Adopt returns the profile's provider of the kind, adding it when a credential
// is found in the profile's environment or another program.
func (r *Registry) Adopt(providers *provider.Registry, cfg *config.Config, kind string) (provider.Instance, string, bool) {
	return r.AdoptAuth(providers, cfg, kind, "")
}

// AdoptAuth returns the profile's provider of the kind, adding it when a
// credential matching auth (or any auth when empty) is detected on this machine.
func (r *Registry) AdoptAuth(providers *provider.Registry, cfg *config.Config, kind string, auth provider.AuthKind) (provider.Instance, string, bool) {
	if instance, ok := providers.First(cfg, kind); ok {
		return instance, "", true
	}
	spec, ok := providers.Spec(kind)
	if !ok || spec.Hidden {
		return provider.Instance{}, "", false
	}
	credential, found := r.Detect(cfg, spec)
	if !found || !hasAuth(credential, spec, auth) {
		return provider.Instance{}, "", false
	}
	instance, err := providers.Add(cfg, spec.Name, "", "", "")
	if err != nil {
		log.Warn().Str("kind", spec.Name).Err(err).Msg("A provider found on this computer could not be added to the profile")
		return provider.Instance{}, "", false
	}
	said := "Added " + instance.Label() + " to your providers. It uses " + Words(credential) + "."
	log.Info().Str("provider", instance.ID).Msg(said)
	return instance, said, true
}

// Kind returns a ready route for the provider kind, adopting and renewing as needed.
func (r *Registry) Kind(ctx context.Context, providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	return r.KindAuth(ctx, providers, cfg, kind, "")
}

// KindAuth returns a ready route for the provider kind matching auth (or any auth when empty).
func (r *Registry) KindAuth(ctx context.Context, providers *provider.Registry, cfg *config.Config, kind string, auth provider.AuthKind) (provider.Route, bool) {
	instance, _, ok := r.AdoptAuth(providers, cfg, kind, auth)
	if !ok {
		return provider.Route{}, false
	}
	return r.routeAuth(ctx, instance, auth, true)
}

// KindView reads a stored route for the provider kind without renewing or adding.
func (r *Registry) KindView(providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	return r.KindViewAuth(providers, cfg, kind, "")
}

// KindViewAuth reads a stored route matching auth without renewing or adding.
func (r *Registry) KindViewAuth(providers *provider.Registry, cfg *config.Config, kind string, auth provider.AuthKind) (provider.Route, bool) {
	instance, ok := providers.First(cfg, kind)
	if !ok {
		return provider.Route{}, false
	}
	return r.routeAuth(context.Background(), instance, auth, false)
}

// Offers reports whether a call to the provider kind can go out now.
func (r *Registry) Offers(providers *provider.Registry, cfg *config.Config, kind string) bool {
	return r.OffersAuth(providers, cfg, kind, "")
}

// OffersAuth reports whether a credential matching auth is available for kind without mutating state.
func (r *Registry) OffersAuth(providers *provider.Registry, cfg *config.Config, kind string, auth provider.AuthKind) bool {
	if instance, ok := providers.First(cfg, kind); ok {
		_, ok := r.routeAuth(context.Background(), instance, auth, false)
		return ok
	}
	spec, ok := providers.Spec(kind)
	if !ok || spec.Hidden {
		return false
	}
	credential, found := r.Detect(cfg, spec)
	return found && hasAuth(credential, spec, auth)
}

func (r *Registry) routeAuth(ctx context.Context, instance provider.Instance, auth provider.AuthKind, renew bool) (provider.Route, bool) {
	if auth == "" {
		if renew {
			route, err := r.Route(ctx, instance, "", nil)
			return route, err == nil && hasRoute(route)
		}
		viewed, err := r.View(instance, "", "", nil)
		return viewed.Route, err == nil && hasRoute(viewed.Route)
	}
	if !instance.Known {
		return provider.Route{}, false
	}
	// A provider with no accounts of its own takes the default profile's provider's accounts after its own credential outside them
	owner := r.accountsOf(instance)
	first, spare, _ := rows(owner)
	seen := map[string]bool{}
	candidates := make([]Account, 0, len(owner.Accounts)+1)
	add := func(account Account) {
		if seen[account.Name] {
			return
		}
		seen[account.Name] = true
		candidates = append(candidates, account)
	}
	if len(instance.Accounts) == 0 {
		add(Outside(instance))
	}
	for _, account := range first {
		add(account)
	}
	for _, account := range spare {
		add(account)
	}
	for _, name := range owner.Accounts {
		add(Of(owner, name))
	}
	add(Outside(instance))

	sole := r.sole(owner)
	for _, account := range candidates {
		credential, ok, _ := r.usable(ctx, instance, account, "", sole, renew)
		if !ok || !hasAuth(credential, instance.Spec, auth) {
			continue
		}
		routeCtx := ctx
		if !renew {
			routeCtx = context.WithValue(context.Background(), viewing{}, true)
		}
		route, err := r.routed(routeCtx, instance, r.base(instance, ""), account, credential, nil, &episode{renewals: map[string]int{}})
		if !renew {
			route.Keeper = nil
		}
		if err == nil && routeMatches(route, instance.Spec, auth) {
			return route, true
		}
	}
	return provider.Route{}, false
}
