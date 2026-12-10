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
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// pickerLimit bounds model list fetches for pickers, settings, and tool schemas.
const pickerLimit = 10 * time.Second

// Services implements OpenAI image generation via either the OpenAI Images API or ChatGPT Codex OAuth.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	models    *models.Models
}

// Register registers the OpenAI image generation service and returns it for settings callbacks.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry, m *models.Models) *Services {
	s := &Services{providers: providers, creds: creds, models: m}
	registry.Register(s)
	return s
}

// list builds a generation.Listing from the OpenAI provider models merged with models.dev metadata.
func (s *Services) list(cfg *config.Config, route provider.Route) generation.Listing {
	return generation.Listing{Service: openaiconfig.Name, Name: "image", Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return shaping.Rows(ctx, s.models, cfg, route) }}
}

// codexList returns the Codex image model listing under its own cache namespace, isolated from the public OpenAI API.
func codexList() generation.Listing {
	return generation.Listing{Service: openaiconfig.CodexAlias, Name: "image"}
}

// backend returns the refusal/learning namespace for the active OpenAI image backend: Codex OAuth vs the public OpenAI API.
func (s *Services) backend(cfg *config.Config) string {
	if s.usingOAuth(cfg) {
		return openaiconfig.CodexAlias
	}
	return openaiconfig.Name
}

// usingOAuth reports whether OpenAI image generation should route through the ChatGPT/Codex backend.
// Only an OpenAI-spec provider authenticated with OAuth uses the Codex endpoint; non-OpenAI OAuth endpoints keep the standard Images API path.
func (s *Services) usingOAuth(cfg *config.Config) bool {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if instance.Spec.Name != openaiprovider.Name {
				return false
			}
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil {
				return viewed.Route.Auth == provider.AuthOAuth
			}
		}
		return false
	}
	if instance, ok := s.providers.First(cfg, openaiprovider.Name); ok {
		if viewed, err := s.creds.View(instance, "", "", nil); err == nil {
			if viewed.Route.Auth == provider.AuthOAuth {
				return true
			}
			if viewed.Route.APIKey != "" {
				return false
			}
		}
	}
	return !s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey) &&
		s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthOAuth)
}

// imageModels returns OpenAI image models for pickers, prioritizing known image generators.
func (s *Services) imageModels(ctx context.Context, cfg *config.Config) []generation.Model {
	if s.usingOAuth(cfg) {
		rows, _ := generation.Listed(ctx, cfg, codexList(), false)
		return rows
	}
	rows, _ := generation.Listed(ctx, cfg, s.list(cfg, s.view(cfg)), false)
	return shaping.Offered(cfg, openaiconfig.Name, rows, generation.Image)
}

// imageDefault returns the fallback OpenAI model ID when no model is configured.
func (s *Services) imageDefault(ctx context.Context, cfg *config.Config) string {
	if s.usingOAuth(cfg) {
		return generation.Default(ctx, cfg, codexList(), nil)
	}
	return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg)), shaping.Fits(cfg, openaiconfig.Name, generation.Image))
}

// chosen returns the configured OpenAI model or falls back to the default model.
func (s *Services) chosen(cfg *config.Config) string {
	if model := strings.TrimSpace(cfg.GetString(openaiconfig.Model)); model != "" {
		return model
	}
	ctx, cancel := context.WithTimeout(context.Background(), pickerLimit)
	defer cancel()
	return s.imageDefault(ctx, cfg)
}

// takes returns edit and reference image limits for the active OpenAI model.
func (s *Services) takes(cfg *config.Config) generation.ImageTakes {
	model := s.chosen(cfg)
	known := generation.Known(cfg, s.backend(cfg), generation.Model{ID: model})
	_, refused := known.Refused[shaping.Edits]
	return generation.ImageTakes{Edits: !refused, References: shaping.References(known)}
}

// Qualities returns learned quality options for the active OpenAI model.
func (s *Services) Qualities(cfg *config.Config, _ string) []config.Option {
	model := s.chosen(cfg)
	return shaping.Options(generation.Known(cfg, s.backend(cfg), generation.Model{ID: model}).Qualities)
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{
		{
			Name:    openaiconfig.Name,
			Aliases: []string{openaiconfig.CodexAlias},
			Title:   "OpenAI",
			Ready:   s.anyReady,
			Setup: generation.Setup{Badge: "paid", Prompt: "OpenAI API key", Link: "https://platform.openai.com/api-keys",
				Providers: []string{openaiprovider.Name}},
			Images: &generation.Images{
				About:    "Images and edits from OpenAI",
				Section:  openaiconfig.Key,
				Model:    openaiconfig.Model,
				Models:   s.imageModels,
				Default:  s.imageDefault,
				Takes:    s.takes,
				Generate: s.generate,
			},
		},
	}
}
