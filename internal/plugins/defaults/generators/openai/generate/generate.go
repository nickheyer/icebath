package generate

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
	codexprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// pickerLimit bounds how long a picker, a setting or a tool schema waits for a model list that is read again.
const pickerLimit = 10 * time.Second

// Services draws through OpenAI's images API with the profile's OpenAI key, and through the ChatGPT images endpoint with the Codex sign-in.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	models    *models.Models
}

// Register adds both services and returns them, for the settings that offer what their refusals taught.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry, m *models.Models) *Services {
	s := &Services{providers: providers, creds: creds, models: m}
	registry.Register(s)
	return s
}

// list returns the OpenAI image list for the route: the OpenAI provider's model listing, each row with the facts that the listing and the
// models.dev registry state.
func (s *Services) list(cfg *config.Config, route provider.Route) generation.Listing {
	return generation.Listing{Service: openaiconfig.Name, Name: "image", Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return shaping.Rows(ctx, s.models, cfg, route) }}
}

// codexList returns the ChatGPT images endpoint's list. The endpoint has no listing, so it is what its refusals taught.
func codexList() generation.Listing {
	return generation.Listing{Service: openaiconfig.Codex, Name: "image"}
}

// imageModels returns the rows that the OpenAI picker offers: models stated to draw first, then models with an unstated output.
func (s *Services) imageModels(ctx context.Context, cfg *config.Config) []generation.Model {
	rows, _ := generation.Listed(ctx, cfg, s.list(cfg, s.view(cfg)), false)
	return shaping.Offered(cfg, openaiconfig.Name, rows, generation.Image)
}

// imageDefault returns the model OpenAI draws with when its setting is empty: the first listed model stated to draw.
func (s *Services) imageDefault(ctx context.Context, cfg *config.Config) string {
	return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg)), shaping.Fits(cfg, openaiconfig.Name, generation.Image))
}

func (s *Services) codexModels(ctx context.Context, cfg *config.Config) []generation.Model {
	rows, _ := generation.Listed(ctx, cfg, codexList(), false)
	return rows
}

func (s *Services) codexDefault(ctx context.Context, cfg *config.Config) string {
	return generation.Default(ctx, cfg, codexList(), nil)
}

// chosen returns the model the service's setting names, otherwise its default, waiting a short while at most for a list read again.
func (s *Services) chosen(cfg *config.Config, service string) string {
	setting, fallback := openaiconfig.Model, s.imageDefault
	if service == openaiconfig.Codex {
		setting, fallback = openaiconfig.CodexModel, s.codexDefault
	}
	if model := strings.TrimSpace(cfg.GetString(setting)); model != "" {
		return model
	}
	ctx, cancel := context.WithTimeout(context.Background(), pickerLimit)
	defer cancel()
	return fallback(ctx, cfg)
}

// takes returns what the service's model accepts: edits unless the service refused them for it, with as many pictures as a refusal stated.
func (s *Services) takes(service string) func(cfg *config.Config) generation.ImageTakes {
	return func(cfg *config.Config) generation.ImageTakes {
		model := s.chosen(cfg, service)
		known := generation.Known(cfg, service, generation.Model{ID: model})
		_, refused := known.Refused[shaping.Edits]
		return generation.ImageTakes{Edits: !refused, References: shaping.References(known)}
	}
}

// Qualities returns the image qualities that the service's refusals taught for the model its settings choose.
func (s *Services) Qualities(cfg *config.Config, service string) []config.Option {
	model := s.chosen(cfg, service)
	return shaping.Options(generation.Known(cfg, service, generation.Model{ID: model}).Qualities)
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{
		{
			Name:  openaiconfig.Name,
			Title: "OpenAI",
			Ready: s.ready,
			Setup: generation.Setup{Badge: "paid", Prompt: "OpenAI API key", Link: "https://platform.openai.com/api-keys",
				Providers: []string{openaiprovider.Name}},
			Images: &generation.Images{
				About:    "Images and edits from OpenAI, needs an OpenAI API key",
				Section:  openaiconfig.Key,
				Model:    openaiconfig.Model,
				Models:   s.imageModels,
				Default:  s.imageDefault,
				Takes:    s.takes(openaiconfig.Name),
				Generate: s.draw,
			},
		},
		{
			Name:  openaiconfig.Codex,
			Title: "OpenAI via ChatGPT",
			Ready: func(cfg *config.Config) bool {
				return s.creds.Offers(s.providers, cfg, codexprovider.Name)
			},
			Setup: generation.Setup{Badge: "free", Providers: []string{codexprovider.Name}},
			Images: &generation.Images{
				About:    "Images from OpenAI with your ChatGPT sign-in, no API key needed",
				Section:  openaiconfig.CodexKey,
				Model:    openaiconfig.CodexModel,
				Models:   s.codexModels,
				Default:  s.codexDefault,
				Takes:    s.takes(openaiconfig.Codex),
				Generate: s.drawCodex,
			},
		},
	}
}
