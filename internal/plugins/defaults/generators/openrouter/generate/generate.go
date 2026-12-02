package generate

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openrouter/config"
	openrouterprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// OpenRouter's images and videos, with the catalogs they read kept per address and key: the ids of the Image API, the picker rows of
// each live catalog, and the video models
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	ids       generation.Catalogs[map[string]bool]
	rows      generation.Catalogs[[]generation.Model]
	videos    generation.Catalogs[[]map[string]any]
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(&Services{providers: providers, creds: creds,
		ids:    generation.Catalogs[map[string]bool]{Fresh: idsTTL, Retry: generation.Retry},
		rows:   generation.Catalogs[[]generation.Model]{Fresh: rowsTTL, Retry: generation.Retry},
		videos: generation.Catalogs[[]map[string]any]{Fresh: videoCatalogTTL, Retry: generation.Retry}})
}

// Key and address of the profile's OpenRouter provider or OpenRouter key, false when there is neither
func (s *Services) route(cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(s.providers, cfg, openrouterprovider.Name)
	if !ok {
		return provider.Route{}, false
	}
	route.BaseURL = strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if route.BaseURL == "" {
		route.BaseURL = openrouterprovider.BaseURL
	}
	route.Provider, route.Spec = openrouterprovider.Name, openrouterprovider.Name
	return route, true
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  openrouterconfig.Name,
		Title: "OpenRouter",
		Ready: func(cfg *config.Config) bool {
			_, ok := s.creds.GlanceKind(s.providers, cfg, openrouterprovider.Name)
			return ok
		},
		Setup: generation.Setup{Badge: "paid", Prompt: "OpenRouter API key", Link: "https://openrouter.ai/keys",
			Providers: []string{openrouterprovider.Name}},
		Images: &generation.Images{
			About:    "Many image models in one place, needs an OpenRouter API key",
			Section:  openrouterconfig.Key,
			Model:    openrouterconfig.Model,
			Models:   s.imageModels,
			Default:  func(context.Context, *config.Config) string { return chatDefault },
			Takes:    imageTakes,
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:    "Many video models in one place, needs an OpenRouter API key",
			Section:  openrouterconfig.VideoKey,
			Model:    openrouterconfig.VideoModel,
			Models:   s.videoModels,
			Default:  func(context.Context, *config.Config) string { return videoDefault },
			Takes:    s.videoTakes,
			Generate: s.makeVideo,
		},
	}}
}
