package generate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/models"
	metaaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/metaai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	metaaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// services draws through the Meta Model API's OpenAI-compatible images endpoint, with the models the Meta provider's listing gives.
type services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	models    *models.Models
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry, m *models.Models) {
	registry.Register(&services{providers: providers, creds: creds, models: m})
}

// route returns the profile's Meta provider key and address. The provider is added when a Meta key is first found for it.
func (s *services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, metaaiprovider.Name)
	return shaped(route), ok
}

// view returns the profile's stored Meta provider for the pickers, with nothing renewed or added.
func (s *services) view(cfg *config.Config) provider.Route {
	route, _ := s.creds.KindView(s.providers, cfg, metaaiprovider.Name)
	return shaped(route)
}

// shaped returns the route, with Meta's own address when the route has no address.
func shaped(route provider.Route) provider.Route {
	route.BaseURL = strings.TrimRight(strs.Filled(route.BaseURL, metaaiprovider.BaseURL), "/")
	route.Spec = metaaiprovider.Name
	return route
}

// list returns Meta's image list for the route: the Meta provider's model listing, each row with the facts that the listing and the
// models.dev registry state.
func (s *services) list(cfg *config.Config, route provider.Route) generation.Listing {
	return generation.Listing{Service: metaaiconfig.Name, Name: "image", Source: []string{route.BaseURL, route.APIKey},
		Read: func(ctx context.Context) ([]generation.Model, error) { return shaping.Rows(ctx, s.models, cfg, route) }}
}

func (s *services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  metaaiconfig.Name,
		Title: "Meta AI",
		Ready: func(cfg *config.Config) bool {
			return s.creds.Offers(s.providers, cfg, metaaiprovider.Name)
		},
		Setup: generation.Setup{Badge: "paid", Prompt: "Meta Model API key", Link: "https://api.meta.ai", Providers: []string{metaaiprovider.Name}},
		Images: &generation.Images{
			About:   "Images from the Meta Model API, needs a Meta API key",
			Section: metaaiconfig.Key,
			Model:   metaaiconfig.Model,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, _ := generation.Listed(ctx, cfg, s.list(cfg, s.view(cfg)), false)
				return shaping.Offered(cfg, metaaiconfig.Name, rows, generation.Image)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.list(cfg, s.view(cfg)), shaping.Fits(cfg, metaaiconfig.Name, generation.Image))
			},
			Takes:    func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: s.draw,
		},
	}}
}

// draw draws from text through Meta's OpenAI-compatible images API and keeps the picture in the cache under the type its bytes show. The
// request is sent the plain way, and a refusal that says how to shape it is kept for the model and the request sent once more.
func (s *services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: metaaiconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	route, ok := s.route(ctx, cfg)
	if !ok {
		return generation.Call{Provider: metaaiconfig.Name, Aspect: aspect}.Fail(metaaiprovider.MetaModelAPIKeyEnv+" not set. The user connects Meta in "+
			"/providers, or picks another image service with /images.", "auth_required")
	}
	list := s.list(cfg, route)
	model := strings.TrimSpace(request.Model)
	chosen := model == ""
	if chosen {
		var err error
		if model, err = generation.Choose(ctx, cfg, metaaiconfig.Model, list, shaping.Fits(cfg, metaaiconfig.Name, generation.Image)); err != nil {
			return generation.Call{Provider: metaaiconfig.Name, Prompt: prompt, Aspect: aspect}.Fail(err.Error(), "no_model_available")
		}
	}
	call := generation.Call{Provider: metaaiconfig.Name, Model: model, Prompt: prompt, Aspect: aspect}
	client := generation.OpenAI{BaseURL: route.BaseURL, Key: route.APIKey, Env: cfg.Getenv}
	started := time.Now()
	var reply, body map[string]any
	var notes []string
	for attempt := 0; ; attempt++ {
		rows, _ := generation.Listed(ctx, cfg, list, false)
		row, found := generation.FindModel(rows, model)
		if !found {
			row = generation.Model{ID: model}
		}
		known := generation.Known(cfg, metaaiconfig.Name, row)
		notes = nil
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		body = map[string]any{"model": model, "prompt": sent, "size": generation.Size(aspect, known.Sizes), "n": 1}
		shaping.Apply(known, body)
		var err error
		if reply, err = client.Images(ctx, body); err == nil {
			break
		}
		refusal, field, refused := shaping.Refused(err, body)
		switch {
		case refused && field == "model":
			generation.Refuse(cfg, metaaiconfig.Name, model, "model", "")
			if len(refusal.Accepted) > 0 {
				generation.Taught(cfg, list, generation.Image, refusal.Accepted)
				if attempt == 0 && chosen {
					model, call.Model = refusal.Accepted[0], refusal.Accepted[0]
					continue
				}
			}
		case refused && attempt == 0 && shaping.Teach(cfg, metaaiconfig.Name, model, body, refusal, field):
			continue
		}
		log.Debug().Err(err).Msg("Meta image generation failed")
		return call.Fail(fmt.Sprintf("Meta image generation failed: %v", err), "api_error")
	}
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("Meta response has no image data", "empty_response")
	}
	first := data[0]
	path, failure := shaping.Picture(ctx, job, call, generation.Text(first, "b64_json"), generation.Text(first, "url"), "meta_"+model, "Meta",
		route.BaseURL)
	if failure != nil {
		return *failure
	}
	shaping.Worked(cfg, metaaiconfig.Name, model, generation.Image, time.Since(started))
	extra := map[string]any{}
	if size, ok := body["size"]; ok {
		extra["size"] = size
	}
	if revised := generation.Text(first, "revised_prompt"); revised != "" {
		extra["revised_prompt"] = revised
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	return call.Made(path, "text", extra)
}
