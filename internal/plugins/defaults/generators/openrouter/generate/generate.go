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

// pickerLimit bounds how long a picker, a setting or a tool schema waits for a model list that is read again.
const pickerLimit = 10 * time.Second

// Services makes OpenRouter's images and videos, with the models OpenRouter's own image, model and video listings give.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

// Register adds the service and returns it, for the settings that offer what its listings and refusals state.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) *Services {
	s := &Services{providers: providers, creds: creds}
	registry.Register(s)
	return s
}

// route returns the profile's OpenRouter provider key and address. The provider is added when an OpenRouter key is first found for it.
// It is false without a provider and a key.
func (s *Services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, openrouterprovider.Name)
	return shaped(route), ok
}

// view returns the profile's stored OpenRouter provider for the pickers, with nothing renewed or added. Without a provider it is
// OpenRouter's own address without a key.
func (s *Services) view(cfg *config.Config) provider.Route {
	route, _ := s.creds.KindView(s.providers, cfg, openrouterprovider.Name)
	return shaped(route)
}

// shaped returns the route, with OpenRouter's own address when the route has no address.
func shaped(route provider.Route) provider.Route {
	route.BaseURL = strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if route.BaseURL == "" {
		route.BaseURL = openrouterprovider.BaseURL
	}
	route.Spec = openrouterprovider.Name
	return route
}

// waiting returns a context that a picker, a setting or a tool schema reads a list under.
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
			About:   "Many image models in one place, needs an OpenRouter API key",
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
			About:   "Many video models in one place, needs an OpenRouter API key",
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
