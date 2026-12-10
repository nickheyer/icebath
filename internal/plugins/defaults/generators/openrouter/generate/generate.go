package generate

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openrouter/config"
	openrouterprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// pickerLimit bounds model list fetches for pickers, settings, and tool schemas.
const pickerLimit = 10 * time.Second

// Services implements OpenRouter image and video generation.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

// Register registers the OpenRouter generation service and returns it for settings callbacks.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) *Services {
	s := &Services{providers: providers, creds: creds}
	registry.Register(s)
	return s
}

// route resolves the OpenRouter provider credentials and base URL for the profile.
func (s *Services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, openrouterprovider.Name)
	return shaped(route), ok
}

// view reads the stored OpenRouter provider route for pickers without refreshing credentials.
func (s *Services) view(cfg *config.Config) provider.Route {
	route, _ := s.creds.KindView(s.providers, cfg, openrouterprovider.Name)
	return shaped(route)
}

// shaped normalizes the OpenRouter route and applies the default base URL if empty.
func shaped(route provider.Route) provider.Route {
	route.BaseURL = strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if route.BaseURL == "" {
		route.BaseURL = openrouterprovider.BaseURL
	}
	route.Spec = openrouterprovider.Name
	return route
}

// waiting returns a timeout context bounded by pickerLimit.
func waiting() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), pickerLimit)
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
			About:   "Image models from OpenRouter using an OpenRouter API key",
			Section: openrouterconfig.Key,
			Model:   openrouterconfig.Model,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, _ := generation.Listed(ctx, cfg, s.imageList(cfg, s.view(cfg)), false)
				return shaping.Offered(cfg, openrouterconfig.Name, rows, generation.Image)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.imageList(cfg, s.view(cfg)), shaping.Fits(cfg, openrouterconfig.Name, generation.Image))
			},
			Takes:    s.imageTakes,
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:   "Video models from OpenRouter using an OpenRouter API key",
			Section: openrouterconfig.VideoKey,
			Model:   openrouterconfig.VideoModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, _ := generation.Listed(ctx, cfg, s.videoList(cfg, s.view(cfg)), false)
				return shaping.Offered(cfg, openrouterconfig.Name, rows, generation.Video)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.videoList(cfg, s.view(cfg)), shaping.Fits(cfg, openrouterconfig.Name, generation.Video))
			},
			Takes:    s.videoTakes,
			Generate: s.makeVideo,
		},
	}}
}
