package generate

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// endpoint returns the address and key for OpenAI image requests: the provider in the Provider setting, otherwise the profile's OpenAI
// provider, which is added when an OpenAI key is first found for it. The request's account is used, and its sign-in is renewed when due.
func (s *Services) endpoint(ctx context.Context, cfg *config.Config) provider.Route {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if route, err := s.creds.Route(ctx, instance, "", nil); err == nil {
				return openAIRoute(route)
			}
		}
	}
	route, _ := s.creds.KindAuth(ctx, s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
	return openAIRoute(route)
}

// view returns endpoint's stored route for the pickers, with nothing renewed or added.
func (s *Services) view(cfg *config.Config) provider.Route {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil {
				return openAIRoute(viewed.Route)
			}
		}
	}
	route, _ := s.creds.KindViewAuth(s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
	return openAIRoute(route)
}

// ready reports whether OpenAI images can be made now via API key.
func (s *Services) ready(cfg *config.Config) bool {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil && viewed.Route.APIKey != "" {
				return true
			}
		}
	}
	return s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
}

// anyReady reports whether OpenAI images can be made via API key or ChatGPT OAuth.
func (s *Services) anyReady(cfg *config.Config) bool {
	return s.ready(cfg) || s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthOAuth)
}

// generate routes image requests through ChatGPT OAuth or the OpenAI Images API.
func (s *Services) generate(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	if s.usingOAuth(job.Config) {
		return s.drawCodex(ctx, job, request)
	}
	return s.draw(ctx, job, request)
}

// openAIRoute returns the route, with OpenAI's own address when the route has no address.
func openAIRoute(route provider.Route) provider.Route {
	route.Spec = openaiprovider.Name
	route.BaseURL = strings.TrimRight(cmp.Or(route.BaseURL, generation.OpenAIBase), "/")
	return route
}

// quality returns the quality setting's value to send for the model, and a note when the model's refusals listed it as not accepted.
func quality(cfg *config.Config, setting string, known generation.Model) (string, string) {
	asked := strings.TrimSpace(cfg.GetString(setting))
	if asked == "" || len(known.Qualities) == 0 || slices.Contains(known.Qualities, asked) {
		return asked, ""
	}
	return "", fmt.Sprintf("quality '%s' is not accepted by this model (it accepts %s), so the model's default was used", asked,
		strings.Join(known.Qualities, ", "))
}

// draw draws or edits through the OpenAI images API and keeps the picture in the cache. The request is sent the plain way, and a refusal
// that says how to shape it is kept for the model and the request sent once more.
func (s *Services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if _, ok := s.providers.Instance(cfg, name); !ok {
			log.Warn().Msgf("The image_gen.openai.provider setting '%s' does not match any of the profile's providers", name)
		}
	}
	route := s.endpoint(ctx, cfg)
	if route.APIKey == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("No OpenAI key is set. The user connects OpenAI in /providers, "+
			"or picks another image service with /images.", "auth_required")
	}
	list := s.list(cfg, route)
	fits := shaping.Fits(cfg, openaiconfig.Name, generation.Image)
	model := strings.TrimSpace(request.Model)
	chosen := model == ""
	if chosen {
		var err error
		if model, err = generation.Choose(ctx, cfg, openaiconfig.Model, list, fits); err != nil {
			return generation.Call{Provider: openaiconfig.Name, Prompt: prompt, Aspect: aspect}.Fail(err.Error(), "no_model_available")
		}
	}
	call := generation.Call{Provider: openaiconfig.Name, Model: model, Prompt: prompt, Aspect: aspect}
	// The OpenAI provider's organization and project settings, otherwise OPENAI_ORG_ID and OPENAI_PROJECT_ID for OpenAI's own host, with
	// the provider's own Headers, the same headers that its model requests send
	spec := provider.Spec{HeaderSources: openaiprovider.Headers}
	if found, ok := s.providers.Spec(openaiprovider.Name); ok {
		spec = found
	}
	additions, failed := spec.Additional(cfg.View(providerconfig.Key).View(cmp.Or(route.Provider, openaiprovider.Name)), route.BaseURL, true, false)
	if failed != nil {
		return call.Fail(failed.Error(), "invalid_headers")
	}
	client := generation.OpenAI{BaseURL: route.BaseURL, Key: route.APIKey, Headers: additions.Header(), Env: cfg.Getenv}
	var uploads []generation.Upload
	for _, source := range request.Sources(-1) {
		data, name, err := job.Read(ctx, source)
		if err != nil {
			return call.Fail(fmt.Sprintf("Could not load source image for editing: %v", err), "io_error")
		}
		uploads = append(uploads, generation.Upload{Name: name, Data: data})
	}
	started := time.Now()
	var reply map[string]any
	var body map[string]any
	var notes []string
	for attempt := 0; ; attempt++ {
		rows, _ := generation.Listed(ctx, cfg, list, false)
		row, ok := generation.FindModel(rows, model)
		if !ok {
			row = generation.Model{ID: model}
		}
		known := generation.Known(cfg, openaiconfig.Name, row)
		asked, note := quality(cfg, openaiconfig.Quality, known)
		notes = nil
		if note != "" {
			notes = append(notes, note)
		}
		sent, cut := shaping.Prompt(known, prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		body = map[string]any{"model": model, "prompt": sent, "size": generation.Size(aspect, known.Sizes), "n": 1}
		if asked != "" {
			body["quality"] = asked
		}
		shaping.Apply(known, body)
		used := uploads
		if most := known.References; most > 0 && len(used) > most {
			notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(used), "image"), most))
			used = used[:most]
		}
		if most := shaping.LargestImage(cfg, openaiconfig.Name, model); most > 0 {
			for _, upload := range used {
				if int64(len(upload.Data)) > most {
					return call.Fail(fmt.Sprintf("Source image %s is over the %s limit OpenAI accepts for this model.", upload.Name, strs.Size(float64(most))),
						"invalid_image_input")
				}
			}
		}
		var err error
		if len(used) > 0 {
			reply, err = client.Edit(ctx, body, used)
		} else {
			reply, err = client.Images(ctx, body)
		}
		if err == nil {
			uploads = used
			break
		}
		refusal, field, refused := shaping.Refused(err, body)
		switch {
		case refused && field == "model" && len(used) > 0:
			generation.Refuse(cfg, openaiconfig.Name, model, shaping.Edits, "")
		case refused && field == "model":
			generation.Refuse(cfg, openaiconfig.Name, model, "model", "")
			if len(refusal.Accepted) > 0 {
				generation.Taught(cfg, list, generation.Image, refusal.Accepted)
				if attempt == 0 && chosen {
					model, call.Model = refusal.Accepted[0], refusal.Accepted[0]
					continue
				}
			}
		case refused && attempt == 0 && shaping.Teach(cfg, openaiconfig.Name, model, body, refusal, field):
			continue
		}
		verb := "generation"
		if len(used) > 0 {
			verb = "editing"
		}
		log.Debug().Err(err).Msg("OpenAI image " + verb + " failed")
		return call.Fail(fmt.Sprintf("OpenAI image %s failed: %v", verb, err), "api_error")
	}
	route.Model = model
	job.Record(route, reply["usage"])
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("OpenAI did not return any image data", "empty_response")
	}
	first := data[0]
	path, failure := shaping.Picture(ctx, job, call, generation.Text(first, "b64_json"), generation.Text(first, "url"), "openai_"+model, "OpenAI",
		route.BaseURL)
	if failure != nil {
		return *failure
	}
	shaping.Worked(cfg, openaiconfig.Name, model, generation.Image, time.Since(started))
	extra := map[string]any{"size": strs.Nullable(text(body["size"])), "quality": strs.Nullable(text(body["quality"]))}
	if reported := generation.Text(reply, "quality"); reported != "" {
		extra["reported_quality"] = reported
	}
	if reported := generation.Text(reply, "size"); reported != "" {
		extra["reported_size"] = reported
	}
	if revised := generation.Text(first, "revised_prompt"); revised != "" {
		extra["revised_prompt"] = revised
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	modality := "text"
	if len(uploads) > 0 {
		modality = "image"
	}
	return call.Made(path, modality, extra)
}

// text returns a request field's value as text, empty when it was not sent.
func text(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}
