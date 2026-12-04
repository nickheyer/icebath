package generate

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	metaaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/metaai/config"
	metaaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type services struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) {
	registry.Register(services{providers, creds})
}

// Key and address of the profile's Meta provider, added the first time a Meta key is found for it
func (s services) route(ctx context.Context, cfg *config.Config) (provider.Route, bool) {
	route, ok := s.creds.Kind(ctx, s.providers, cfg, metaaiprovider.Name)
	route.BaseURL = strings.TrimRight(strs.Filled(route.BaseURL, metaaiprovider.BaseURL), "/")
	route.Spec = metaaiprovider.Name
	return route, ok
}

func (s services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  metaaiconfig.Name,
		Title: "Meta AI",
		Ready: func(cfg *config.Config) bool {
			return s.creds.Offers(s.providers, cfg, metaaiprovider.Name)
		},
		Setup: generation.Setup{Badge: "paid", Prompt: "Meta Model API key", Link: "https://api.meta.ai", Providers: []string{metaaiprovider.Name}},
		Images: &generation.Images{
			About:   "Images from Meta's Muse model, needs a Meta API key",
			Section: metaaiconfig.Key,
			Model:   metaaiconfig.Model,
			Models: func(context.Context, *config.Config) []generation.Model {
				return []generation.Model{{ID: metaaiconfig.DefaultModel, Title: "Muse Image 1.0", Speed: "About 10 seconds", Strengths: "Images from the Meta Model API", Price: "$0.01 an image"}}
			},
			Default:  func(context.Context, *config.Config) string { return metaaiconfig.DefaultModel },
			Takes:    func(*config.Config) generation.ImageTakes { return generation.ImageTakes{} },
			Generate: s.draw,
		},
	}}
}

// Draws from text through Meta's OpenAI compatible images API and keeps the WebP picture in the cache
func (s services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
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
	// The model image_gen.meta-ai.model names as it is, otherwise the default
	id := strs.Filled(request.Model, metaaiconfig.DefaultModel)
	size := generation.Size(aspect)
	call := generation.Call{Provider: metaaiconfig.Name, Model: id, Prompt: prompt, Aspect: aspect}
	reply, err := generation.OpenAI{BaseURL: route.BaseURL, Key: route.APIKey, Env: cfg.Getenv}.Images(ctx, map[string]any{"model": id, "prompt": prompt, "size": size, "n": 1})
	if err != nil {
		log.Debug().Err(err).Msg("Meta image generation failed")
		return call.Fail(fmt.Sprintf("Meta image generation failed: %v", err), "api_error")
	}
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("Meta response contained no image data", "empty_response")
	}
	first := data[0]
	var path string
	switch b64, address := generation.Text(first, "b64_json"), generation.Text(first, "url"); {
	case b64 != "":
		path, err = job.Unpack(generation.Image, b64, "meta", "webp")
	case address != "":
		path, err = job.Download(ctx, generation.Image, address, generation.Fetch{Prefix: "meta", Origin: route.BaseURL})
	default:
		return call.Fail("Meta response contained neither b64_json nor URL", "empty_response")
	}
	if err != nil {
		return call.Fail(fmt.Sprintf("Failed to save Meta image: %v", err), "io_error")
	}
	extra := map[string]any{"size": size}
	if revised := generation.Text(first, "revised_prompt"); revised != "" {
		extra["revised_prompt"] = revised
	}
	return call.Made(path, "text", extra)
}
