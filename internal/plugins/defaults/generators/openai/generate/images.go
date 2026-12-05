package generate

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	openaiapiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Address and key OpenAI image requests take: those of the provider Provider names, otherwise of the profile's OpenAI provider, added the
// first time an OpenAI key is found for it. The account is the one a request goes out with, its sign-in renewed when due
func (s services) endpoint(ctx context.Context, cfg *config.Config) provider.Route {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if route, err := s.creds.Route(ctx, instance, "", nil); err == nil {
				return openAIRoute(route)
			}
		}
	}
	route, _ := s.creds.Kind(ctx, s.providers, cfg, openaiapiconfig.Name)
	return openAIRoute(route)
}

// Whether OpenAI images can be made now, for the page that shows it, read as everything is kept: nothing renewed or added
func (s services) ready(cfg *config.Config) bool {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil && viewed.Route.APIKey != "" {
				return true
			}
		}
	}
	return s.creds.Offers(s.providers, cfg, openaiapiconfig.Name)
}

// The route with OpenAI's own address when it names none
func openAIRoute(route provider.Route) provider.Route {
	route.Spec = openaiapiconfig.Name
	route.BaseURL = strings.TrimRight(cmp.Or(route.BaseURL, generation.OpenAIBase), "/")
	return route
}

// Draws or edits through the OpenAI images API and keeps the picture in the cache
func (s services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if _, ok := s.providers.Instance(cfg, name); !ok {
			log.Warn().Msgf("image_gen.openai.provider '%s' matches no provider of the profile", name)
		}
	}
	route := s.endpoint(ctx, cfg)
	if route.APIKey == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("No OpenAI key is set. The user connects OpenAI in /providers, "+
			"or picks another image service with /images.", "auth_required")
	}
	t := pick(models, request.Model, true)
	call := generation.Call{Provider: openaiconfig.Name, Model: t.id, Prompt: prompt, Aspect: aspect}
	size := generation.Size(aspect)
	// The organization and project of the OpenAI provider's settings, otherwise of OPENAI_ORG_ID and OPENAI_PROJECT_ID for OpenAI's own
	// host, with the provider's own Headers, as its model requests carry them
	spec := provider.Spec{HeaderSources: openaiapiconfig.Headers}
	if found, ok := s.providers.Spec(openaiapiconfig.Name); ok {
		spec = found
	}
	additions, failed := spec.Additional(cfg.View(providerconfig.Key).View(cmp.Or(route.Provider, openaiapiconfig.Name)), route.BaseURL, true, false)
	if failed != nil {
		return call.Fail(failed.Error(), "invalid_headers")
	}
	client := generation.OpenAI{BaseURL: route.BaseURL, Key: route.APIKey, Headers: additions.Header(), Env: cfg.Getenv}
	body := map[string]any{"model": t.api, "prompt": prompt, "size": size, "n": 1}
	if t.quality != "" {
		body["quality"] = t.quality
	}
	sources := request.Sources(16)
	var reply map[string]any
	var err error
	if len(sources) > 0 {
		var uploads []generation.Upload
		for _, source := range sources {
			data, name, err := job.Read(ctx, source)
			if err != nil {
				return call.Fail(fmt.Sprintf("Could not load source image for editing: %v", err), "io_error")
			}
			uploads = append(uploads, generation.Upload{Name: name, Data: data})
		}
		if reply, err = client.Edit(ctx, body, uploads); err != nil {
			log.Debug().Err(err).Msg("OpenAI image edit failed")
			return call.Fail(fmt.Sprintf("OpenAI image editing failed: %v", err), "api_error")
		}
	} else if reply, err = client.Images(ctx, body); err != nil {
		log.Debug().Err(err).Msg("OpenAI image generation failed")
		return call.Fail(fmt.Sprintf("OpenAI image generation failed: %v", err), "api_error")
	}
	route.Model = t.api
	job.Record(route, reply["usage"])
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("OpenAI did not return any image data", "empty_response")
	}
	first := data[0]
	path, failure := job.Picture(ctx, call, generation.Text(first, "b64_json"), generation.Text(first, "url"), "openai_"+t.id, "OpenAI", route.BaseURL)
	if failure != nil {
		return *failure
	}
	extra := map[string]any{"size": size, "quality": strs.Nullable(t.quality)}
	if revised := generation.Text(first, "revised_prompt"); revised != "" {
		extra["revised_prompt"] = revised
	}
	modality := "text"
	if len(sources) > 0 {
		modality = "image"
	}
	return call.Made(path, modality, extra)
}
