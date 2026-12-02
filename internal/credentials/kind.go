package credentials

import (
	"cmp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Route of a tool's call to a kind of model provider, such as an image service that takes the OpenAI key: the profile's provider of the
// kind with the account its choice and rotation give, renewed when due; else a credential of the kind the profile's environment holds, at
// the address its variable sets or the kind's own. False when there is neither
func (r *Registry) Kind(providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	return r.kind(providers, cfg, kind, r.Route)
}

// Route of a tool's call to a kind of model provider as Kind gives it, for a page that shows whether the kind can be used rather than a call
// about to go out: the profile's provider of the kind glanced at, nothing renewed or asked while the page waits and what is due done behind,
// else the credential of the kind the profile's environment holds
func (r *Registry) GlanceKind(providers *provider.Registry, cfg *config.Config, kind string) (provider.Route, bool) {
	return r.kind(providers, cfg, kind, r.Glance)
}

// Route of a tool's call to the kind, the profile's provider of it routed by the way given
func (r *Registry) kind(providers *provider.Registry, cfg *config.Config, kind string, routing func(instance provider.Instance, model string) (provider.Route,
	error)) (provider.Route, bool) {
	if instance, ok := providers.First(cfg, kind); ok {
		route, err := routing(instance, "")
		return route, err == nil && strings.TrimSpace(route.APIKey) != ""
	}
	spec, ok := providers.Spec(kind)
	if !ok {
		return provider.Route{}, false
	}
	credential, ok := r.Detect(cfg, spec)
	if !ok || strings.TrimSpace(credential.APIKey) == "" {
		return provider.Route{}, false
	}
	base := strings.TrimSpace(credential.BaseURL)
	if base == "" && spec.BaseURLEnv != "" {
		base = strings.TrimSpace(cfg.Getenv(spec.BaseURLEnv))
	}
	if base == "" {
		base = spec.BaseURL
	}
	headers := map[string]string{}
	for name, value := range spec.Headers {
		headers[name] = value
	}
	for name, value := range credential.Headers {
		headers[name] = value
	}
	return provider.Route{Provider: spec.Name, Spec: spec.Name, BaseURL: strings.TrimRight(base, "/"), Address: credential.Address,
		APIKey: strings.TrimSpace(credential.APIKey), Headers: headers, Mode: spec.Mode, Auth: cmp.Or(credential.Auth, spec.Auth), Local: spec.Local}, true
}
