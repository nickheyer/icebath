package credentials

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The profile's provider of the kind. When the profile has none and a credential of the kind is found in the profile's environment or in
// another program on this computer, the provider is added to the profile, the first time it is needed, and the sentence that says so is
// given. false when there is neither
func (r *Registry) Adopt(providers *provider.Registry, cfg *config.Config, kind string) (provider.Instance, string, bool) {
	if instance, ok := providers.First(cfg, kind); ok {
		return instance, "", true
	}
	spec, ok := providers.Spec(kind)
	if !ok || spec.Hidden {
		return provider.Instance{}, "", false
	}
	credential, found := r.Detect(cfg, spec)
	if !found || strings.TrimSpace(credential.APIKey) == "" && credential.Sign == nil {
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

// Route of a tool's call to a kind of model provider, such as an image service that takes the OpenAI key: the profile's provider of the
// kind, added to the profile the first time a credential of the kind is found for it, with the account its choice gives, renewed when due.
// False when there is neither
func (r *Registry) Kind(ctx context.Context, providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	instance, _, ok := r.Adopt(providers, cfg, kind)
	if !ok {
		return provider.Route{}, false
	}
	route, err := r.Route(ctx, instance, "", nil)
	return route, err == nil && (strings.TrimSpace(route.APIKey) != "" || route.Sign != nil)
}

// Route of the profile's provider of the kind read as it is kept, for a page or a list that reads what the provider offers: nothing is
// renewed or added. false while the profile has no provider of the kind or it has no credential
func (r *Registry) KindView(providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	instance, ok := providers.First(cfg, kind)
	if !ok {
		return provider.Route{}, false
	}
	viewed, err := r.View(instance, "", "", nil)
	return viewed.Route, err == nil && (strings.TrimSpace(viewed.Route.APIKey) != "" || viewed.Route.Sign != nil)
}

// Whether a tool's call to the kind could go out now, for a page that shows whether the kind can be used: the profile's provider of the
// kind read as it is kept, otherwise a credential of the kind found where Kind would add the provider from. Nothing is renewed or added
func (r *Registry) Offers(providers *provider.Registry, cfg *config.Config, kind string) bool {
	if instance, ok := providers.First(cfg, kind); ok {
		viewed, err := r.View(instance, "", "", nil)
		return err == nil && (strings.TrimSpace(viewed.Route.APIKey) != "" || viewed.Route.Sign != nil)
	}
	spec, ok := providers.Spec(kind)
	if !ok || spec.Hidden {
		return false
	}
	credential, found := r.Detect(cfg, spec)
	return found && (strings.TrimSpace(credential.APIKey) != "" || credential.Sign != nil)
}
