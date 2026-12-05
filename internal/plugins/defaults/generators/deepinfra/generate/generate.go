package generate

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	deepinfraprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// pickerLimit bounds how long a tool schema waits for a model list or a model's request schema that is read again.
const pickerLimit = 10 * time.Second

// services makes DeepInfra's images and videos, with the models DeepInfra's own listing gives.
type services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	models    *models.Models
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry, m *models.Models) {
	registry.Register(&services{providers: providers, creds: creds, models: m})
}

// route returns the profile's DeepInfra provider key and address. The provider is added when a DeepInfra key is first found for it.
func (s *services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, deepinfraprovider.Name)
	return shaped(route), ok
}

// view returns the profile's stored DeepInfra provider for the pickers, with nothing renewed or added.
func (s *services) view(cfg *config.Config) provider.Route {
	route, _ := s.creds.KindView(s.providers, cfg, deepinfraprovider.Name)
	return shaped(route)
}

// shaped returns the route, with DeepInfra's own address when the route has no address.
func shaped(route provider.Route) provider.Route {
	route.BaseURL = strings.TrimRight(strs.Filled(route.BaseURL, deepinfraprovider.BaseURL), "/")
	route.Spec = deepinfraprovider.Name
	return route
}

// list returns DeepInfra's model list for the route and the kind.
func (s *services) list(cfg *config.Config, route provider.Route, kind generation.Kind) generation.Listing {
	return generation.Listing{Service: deepinfraconfig.Name, Name: string(kind), Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return s.read(ctx, cfg, route, kind) }}
}

// rows returns the listed models that a picker offers for the kind.
func (s *services) rows(ctx context.Context, cfg *config.Config, kind generation.Kind) []generation.Model {
	rows, _ := generation.Listed(ctx, cfg, s.list(cfg, s.view(cfg), kind), false)
	return shaping.Offered(cfg, deepinfraconfig.Name, rows, kind)
}

// chosen returns the model in the setting, otherwise the first listed model that makes the kind.
func (s *services) chosen(ctx context.Context, cfg *config.Config, setting string, kind generation.Kind) string {
	if model := strings.TrimSpace(cfg.GetString(setting)); model != "" {
		return model
	}
	return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg), kind), shaping.Fits(cfg, deepinfraconfig.Name, kind))
}

// row returns the model's known facts: its listing row, its published request schema, and the lessons from its refusals.
func (s *services) row(ctx context.Context, cfg *config.Config, route provider.Route, kind generation.Kind, model string) generation.Model {
	rows, _ := generation.Listed(ctx, cfg, s.list(cfg, route, kind), false)
	row, ok := generation.FindModel(rows, model)
	if !ok {
		row = generation.Model{ID: model, Kind: kind}
	}
	stated(s.schema(ctx, cfg, route, model), &row)
	return generation.Known(cfg, deepinfraconfig.Name, row)
}

func (s *services) imageTakes(cfg *config.Config) generation.ImageTakes {
	ctx, cancel := context.WithTimeout(context.Background(), pickerLimit)
	defer cancel()
	row := s.row(ctx, cfg, s.view(cfg), generation.Image, s.chosen(ctx, cfg, deepinfraconfig.Model, generation.Image))
	_, refused := row.Refused[shaping.Edits]
	return generation.ImageTakes{Edits: !refused && shaping.Takes(row, "image"), References: shaping.References(row)}
}

func (s *services) videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := context.WithTimeout(context.Background(), pickerLimit)
	defer cancel()
	row := s.row(ctx, cfg, s.view(cfg), generation.Video, s.chosen(ctx, cfg, deepinfraconfig.VideoModel, generation.Video))
	takes := generation.VideoTakes{Modalities: []string{"text"}, Aspects: row.Aspects, Resolutions: row.Resolutions, MinDuration: row.MinDuration,
		MaxDuration: row.MaxDuration}
	if shaping.Takes(row, "image") {
		takes.Modalities = append(takes.Modalities, "image")
	}
	_, negativeRefused := row.Refused["negative_prompt"]
	_, seedRefused := row.Refused["seed"]
	takes.Negative = !negativeRefused && (row.Schema == nil || named(row.Schema, "negative"))
	takes.Seed = !seedRefused && (row.Schema == nil || named(row.Schema, "seed"))
	return takes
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
			About:   "Open image models, needs a DeepInfra API key",
			Section: deepinfraconfig.Key,
			Model:   deepinfraconfig.Model,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				return s.rows(ctx, cfg, generation.Image)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg), generation.Image), shaping.Fits(cfg, deepinfraconfig.Name, generation.Image))
			},
			Takes:    s.imageTakes,
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:   "Open video models from text or an image, needs a DeepInfra API key",
			Section: deepinfraconfig.VideoKey,
			Model:   deepinfraconfig.VideoModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				return s.rows(ctx, cfg, generation.Video)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg), generation.Video), shaping.Fits(cfg, deepinfraconfig.Name, generation.Video))
			},
			Takes:    s.videoTakes,
			Generate: s.makeVideo,
		},
	}}
}
