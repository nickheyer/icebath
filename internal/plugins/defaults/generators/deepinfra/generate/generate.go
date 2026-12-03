package generate

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/deepinfra/config"
	deepinfraprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// DeepInfra's images and videos, from the tagged catalog the DeepInfra provider keeps
type services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	models    *models.Models
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry, m *models.Models) {
	registry.Register(&services{providers: providers, creds: creds, models: m})
}

// Key and address of the profile's DeepInfra provider, added the first time a DeepInfra key is found for it
func (s *services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, deepinfraprovider.Name)
	route.BaseURL = strings.TrimRight(strs.Filled(route.BaseURL, deepinfraprovider.BaseURL), "/")
	route.Spec = deepinfraprovider.Name
	return route, ok
}

// Models of the catalog whose surface tags hold the tag; none when it can't be read
func (s *services) tagged(ctx context.Context, cfg *config.Config, tag string) []map[string]any {
	route, _ := s.creds.KindView(s.providers, cfg, deepinfraprovider.Name)
	route.BaseURL = strings.TrimRight(strs.Filled(route.BaseURL, deepinfraprovider.BaseURL), "/")
	route.Spec = deepinfraprovider.Name
	items, _ := s.models.Tagged(ctx, cfg, route, tag)
	return items
}

func (s *services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  deepinfraconfig.Name,
		Title: "DeepInfra",
		Ready: func(cfg *config.Config) bool {
			return s.creds.Offers(s.providers, cfg, deepinfraprovider.Name)
		},
		Setup: generation.Setup{Badge: "paid", Prompt: "DeepInfra API key", Link: "https://deepinfra.com/dash/api_keys",
			Providers: []string{deepinfraprovider.Name}},
		Images: &generation.Images{
			About:    "Open image models, needs a DeepInfra API key",
			Section:  deepinfraconfig.Key,
			Model:    deepinfraconfig.Model,
			Models:   s.imageModels,
			Default:  func(ctx context.Context, cfg *config.Config) string { return s.imageModel(ctx, cfg, "") },
			Takes:    func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:   "Open video models from text or an image, needs a DeepInfra API key",
			Section: deepinfraconfig.VideoKey,
			Model:   deepinfraconfig.VideoModel,
			Models:  s.videoModels,
			Default: s.videoDefault,
			Takes: func(*config.Config) generation.VideoTakes {
				return generation.VideoTakes{Modalities: []string{"text", "image"}, Aspects: []string{"16:9", "9:16", "1:1"}, Resolutions: []string{"480p", "720p", "1080p"},
					MinDuration: 1, MaxDuration: 10, Negative: true, Seed: true}
			},
			Generate: s.makeVideo,
		},
	}}
}
