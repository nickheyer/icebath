package generate

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shaping"
	openaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/openai/config"
	openaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// resolveEndpoint resolves the OpenAI API route from the Provider setting or the profile's API-key OpenAI provider.
// When an explicit Provider is configured, missing or unauthenticated providers return an error instead of falling back to public OpenAI.
func (s *Services) resolveEndpoint(ctx context.Context, cfg *config.Config) (provider.Route, error) {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		instance, ok := s.providers.Instance(cfg, name)
		if !ok {
			return provider.Route{}, fmt.Errorf("Configured image generation provider %q does not match any profile provider. "+
				"Configure %q in /providers or clear Provider under OpenAI in /images.", name, name)
		}
		route, err := s.creds.Route(ctx, instance, "", nil)
		if err != nil || strings.TrimSpace(route.APIKey) == "" {
			return provider.Route{}, fmt.Errorf("Configured image generation provider %q has no ready credentials. "+
				"Connect %q in /providers or clear Provider under OpenAI in /images.", name, name)
		}
		return openAIRoute(route), nil
	}
	route, _ := s.creds.KindAuth(ctx, s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
	return openAIRoute(route), nil
}

// view reads the stored OpenAI provider route for pickers without refreshing credentials.
func (s *Services) view(cfg *config.Config) provider.Route {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil {
				return openAIRoute(viewed.Route)
			}
		}
		return provider.Route{}
	}
	route, _ := s.creds.KindViewAuth(s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
	return openAIRoute(route)
}

// ready reports whether an OpenAI API key route is available.
func (s *Services) ready(cfg *config.Config) bool {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		if instance, ok := s.providers.Instance(cfg, name); ok {
			if viewed, err := s.creds.View(instance, "", "", nil); err == nil && viewed.Route.APIKey != "" {
				return true
			}
		}
		return false
	}
	return s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthAPIKey)
}

// anyReady reports whether OpenAI image generation is available via API key or ChatGPT OAuth.
func (s *Services) anyReady(cfg *config.Config) bool {
	if name := strings.TrimSpace(cfg.GetString(openaiconfig.Provider)); name != "" {
		return s.ready(cfg) || s.usingOAuth(cfg)
	}
	return s.ready(cfg) || s.creds.OffersAuth(s.providers, cfg, openaiprovider.Name, provider.AuthOAuth)
}

// generate routes image requests through ChatGPT OAuth or the OpenAI Images API.
func (s *Services) generate(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	if s.usingOAuth(job.Config) {
		return s.drawCodex(ctx, job, request)
	}
	return s.draw(ctx, job, request)
}

// openAIRoute normalizes an OpenAI route and applies the OpenAI provider's base URL if empty.
func openAIRoute(route provider.Route) provider.Route {
	if route.Spec == "" {
		route.Spec = openaiprovider.Name
	}
	route.BaseURL = strings.TrimRight(cmp.Or(route.BaseURL, openaiprovider.BaseURL), "/")
	return route
}

// quality returns the configured quality if supported by known, or drops it with a note.
func quality(cfg *config.Config, setting string, known generation.Model) (string, string) {
	asked := strings.TrimSpace(cfg.GetString(setting))
	if asked == "" || len(known.Qualities) == 0 || slices.Contains(known.Qualities, asked) {
		return asked, ""
	}
	return "", fmt.Sprintf("quality '%s' is not accepted by this model (it accepts %s), so the model default was used", asked,
		strings.Join(known.Qualities, ", "))
}

// draw generates or edits an image via the OpenAI Images API, retrying once if an API error yields a learned parameter fix.
func (s *Services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	route, err := s.resolveEndpoint(ctx, cfg)
	if err != nil {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail(err.Error(), "auth_required")
	}
	if route.APIKey == "" {
		return generation.Call{Provider: openaiconfig.Name, Aspect: aspect}.Fail("No OpenAI API key is set. Connect OpenAI in /providers "+
			"or select another image service with /images.", "auth_required")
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
	// Apply provider org, project, custom route headers, and key header formatting matching chat model requests.
	spec := provider.Spec{HeaderSources: openaiprovider.Headers}
	if found, ok := s.providers.Spec(cmp.Or(route.Spec, openaiprovider.Name)); ok {
		spec = found
	}
	additions, failed := spec.Additional(cfg.View(providerconfig.Key).View(cmp.Or(route.Provider, openaiprovider.Name)), route.BaseURL, true, false)
	if failed != nil {
		return call.Fail(failed.Error(), "invalid_headers")
	}
	headers := map[string]string{}
	for name, value := range additions.Header() {
		headers[name] = value
	}
	for name, value := range route.Headers {
		headers[name] = value
	}
	for name, value := range route.KeyForm().Headers(route.APIKey) {
		headers[name] = value
	}
	client := generation.OpenAI{BaseURL: route.BaseURL, Headers: headers, Env: cfg.Getenv}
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
					return call.Fail(fmt.Sprintf("Source image %s exceeds the %s limit accepted by OpenAI for this model.", upload.Name, strs.Size(float64(most))),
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

// text formats a request field value as a string, or empty if nil.
func text(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}
