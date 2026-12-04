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
		ids:    generation.Catalogs[map[string]bool]{Retry: generation.Retry},
		rows:   generation.Catalogs[[]generation.Model]{Retry: generation.Retry},
		videos: generation.Catalogs[[]map[string]any]{Retry: generation.Retry}})
}

// Key and address of the profile's OpenRouter provider, added the first time an OpenRouter key is found for it. false when there is
// neither
func (s *Services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, openrouterprovider.Name)
	return s.shaped(route, ok)
}

// The profile's OpenRouter provider read as it is kept, for the lists of models: nothing renewed or added
func (s *Services) view(cfg *config.Config) (provider.Route, bool) {
	return s.shaped(s.creds.KindView(s.providers, cfg, openrouterprovider.Name))
}

// The route with OpenRouter's own address when it names none
func (s *Services) shaped(route provider.Route, ok bool) (provider.Route, bool) {
	if !ok {
		return provider.Route{}, false
	}
	route.BaseURL = strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if route.BaseURL == "" {
		route.BaseURL = openrouterprovider.BaseURL
	}
	route.Spec = openrouterprovider.Name
	return route, true
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  openrouterconfig.Name,
		Title: "OpenRouter",
		Ready: func(cfg *config.Config) bool {
			return s.creds.Offers(s.providers, cfg, openrouterprovider.Name)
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
