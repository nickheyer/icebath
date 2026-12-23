package generate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shaping"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	imageLimit = 120 * time.Second
	noKey      = "No xAI credentials found. Connect xAI or xAI OAuth (SuperGrok / Premium+) with /providers, or set XAI_API_KEY."
)

// ratios returns the default xAI aspect ratio of a generic aspect shape, or an empty string for an unknown shape.
func ratios(shape string) string {
	switch shape {
	case "landscape":
		return "16:9"
	case "square":
		return "1:1"
	case "portrait":
		return "9:16"
	}
	return ""
}

// rawBody returns the raw HTTP error body for structured refusal parsing.
func rawBody(_ int, body []byte) string { return string(body) }

// post sends a JSON request to xAI, refreshing Grok OAuth tokens once on 401.
func (s *Services) post(ctx context.Context, cfg *config.Config, bearer web.Bearer, endpoint string, payload map[string]any, limit time.Duration) (any, *generation.Failure) {
	reply, failure := generation.Post(ctx, cfg.Getenv, endpoint, s.routeHeaders(cfg, bearer), payload, limit, limit, "xAI", rawBody)
	if failure == nil || failure.Status != 401 || !bearer.OAuth {
		return reply, failure
	}
	if web.RenewBorrowed(ctx, s.providers, s.creds, cfg, xaiprovider.Name) != nil {
		return reply, failure
	}
	renewed, ok := s.bearer(ctx, cfg)
	if !ok {
		return reply, failure
	}
	return generation.Post(ctx, cfg.Getenv, strings.Replace(endpoint, bearer.BaseURL, renewed.BaseURL, 1), s.routeHeaders(cfg, renewed), payload, limit,
		limit, "xAI", rawBody)
}

// fileExists reports whether path resolves to a regular local file.
func fileExists(path string) bool {
	return fsx.IsFile(fsx.ExpandHome(strings.TrimSpace(path)))
}

// field converts a remote URL or local file into an xAI image_url object.
func field(job *generation.Job, source string) (map[string]any, error) {
	if generation.Remote(source) {
		return map[string]any{"url": source, "type": "image_url"}, nil
	}
	data, err := job.Local(source)
	if err != nil {
		return nil, err
	}
	extension := strings.TrimPrefix(strings.ToLower(filepath.Ext(source)), ".")
	switch extension {
	case "":
		extension = "png"
	case "jpg":
		extension = "jpeg"
	}
	return map[string]any{"url": generation.DataURL("image/"+extension, data), "type": "image_url"}, nil
}

// draw generates or edits an image via xAI, optionally stores it in xAI storage, and retries once if an API error teaches a parameter fix.
func (s *Services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	bearer, ok := s.bearer(ctx, cfg)
	source := strings.TrimSpace(bearer.Source)
	if source == "" {
		source = xaiconfig.Name
	}
	aspect := generation.Aspect(request.Aspect)
	if strings.TrimSpace(request.Prompt) == "" {
		return generation.Call{Provider: source, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	if !ok {
		return generation.Call{Provider: source, Aspect: strings.TrimSpace(request.Aspect)}.Fail(noKey, "missing_api_key")
	}
	sources := request.Sources(-1)
	edit := len(sources) > 0
	wanted := []string{}
	if edit {
		wanted = append(wanted, "image")
	}
	list := s.imageList(cfg, bearer)
	model, _, note, err := pick(ctx, cfg, list, xaiconfig.ImageModel, request.Model, wanted...)
	if err != nil {
		return generation.Call{Provider: source, Prompt: request.Prompt, Aspect: aspect}.Fail(err.Error(), "no_model_available")
	}
	call := generation.Call{Provider: source, Model: model, Prompt: request.Prompt, Aspect: aspect}
	for i, ref := range sources {
		if generation.Remote(ref) {
			continue
		}
		if refusal := job.Unreadable(fsx.ExpandHome(strings.TrimSpace(ref))); refusal != "" {
			return call.Fail("Could not load source image for editing: "+refusal, "io_error")
		}
		if fileExists(ref) {
			continue
		}
		field := "reference_image_urls"
		if i == 0 && strings.TrimSpace(request.Image) == ref {
			field = "image_url"
		}
		return call.Fail(field+" must be a public HTTPS URL or data URI "+publicHint, "invalid_image_url")
	}
	var fields []any
	for _, ref := range sources {
		f, err := field(job, ref)
		if err != nil {
			return call.Fail("Could not load source image for editing: "+err.Error(), "io_error")
		}
		fields = append(fields, f)
	}
	st := storageOf(cfg, xaiconfig.ImageKey)
	endpoint := bearer.BaseURL + "/images/generations"
	if edit {
		endpoint = bearer.BaseURL + "/images/edits"
	}
	notice := st.once(cfg, "image_gen")
	started := time.Now()
	var reply any
	var payload map[string]any
	var notes []string
	for attempt := 0; ; attempt++ {
		rows, _ := generation.Listed(ctx, cfg, list, false)
		known, found := shaping.Find(rows, model)
		if !found {
			known = generation.Known(cfg, xaiconfig.Name, generation.Model{ID: model})
		}
		notes = nil
		if note != "" {
			notes = append(notes, note)
		}
		prompt, cut := shaping.Prompt(known, request.Prompt)
		if cut {
			notes = append(notes, fmt.Sprintf("the prompt was cut to the model's %d character limit", known.Prompt))
		}
		payload = map[string]any{"model": model, "prompt": prompt}
		if edit {
			used := fields
			if most := known.References; most > 0 && len(used) > most {
				notes = append(notes, fmt.Sprintf("%s supplied but this model accepts %d, so the extras were dropped", strs.Count(len(used), "image"), most))
				used = used[:most]
			}
			if len(used) == 1 {
				payload["image"] = used[0]
			} else {
				payload["images"] = used
			}
		} else {
			ratio := ratios(aspect)
			payload["aspect_ratio"] = strs.Filled(generation.Nearest(ratio, known.Aspects), ratio)
			if resolution := strings.TrimSpace(cfg.GetString(xaiconfig.Resolution)); resolution != "" {
				if len(known.Resolutions) == 0 || slices.Contains(known.Resolutions, resolution) {
					payload["resolution"] = resolution
				} else {
					notes = append(notes, fmt.Sprintf("resolution '%s' is not accepted by this model (accepted: %s), using the model default",
						resolution, strings.Join(known.Resolutions, ", ")))
				}
			}
		}
		shaping.Apply(known, payload)
		if options := st.options("icebath-xai-image", "png"); options != nil {
			payload["storage_options"] = options
		}
		var failure *generation.Failure
		if reply, failure = s.post(ctx, cfg, bearer, endpoint, payload, imageLimit); failure == nil {
			break
		}
		if failure.Kind != "http" {
			return call.Fail(failure.Error, failure.Type)
		}
		refusal, field, refused := shaping.Read(failure.Status, failure.Message, payload)
		switch {
		case refused && field == "model":
			generation.Refuse(cfg, xaiconfig.Name, model, "model", "")
		case refused && attempt == 0 && shaping.Teach(cfg, xaiconfig.Name, model, payload, refusal, field):
			continue
		}
		said := generation.Message(failure.Status, []byte(failure.Message))
		log.Error().Msgf("xAI image gen failed (%d): %s", failure.Status, said)
		return call.Fail(fmt.Sprintf("xAI image generation failed (%d): %s", failure.Status, said), failure.Type)
	}
	data := generation.List(reply, "data")
	if len(data) == 0 {
		return call.Fail("xAI did not return any image data", "empty_response")
	}
	first := generation.Object(data[0])
	output := generation.Object(first["file_output"])
	public := generation.Text(output, "public_url")
	image := public
	if public == "" {
		path, failed := shaping.Picture(ctx, job, generation.Call{Provider: xaiconfig.Name, Model: model, Prompt: request.Prompt, Aspect: aspect},
			generation.Text(first, "b64_json"), generation.Text(first, "url"), "xai_"+model, "xAI", bearer.BaseURL)
		if failed != nil {
			return *failed
		}
		image = path
	}
	shaping.Worked(cfg, xaiconfig.Name, model, generation.Image, time.Since(started))
	extra := map[string]any{"storage_enabled": st.enabled}
	if resolution, ok := payload["resolution"]; ok {
		extra["resolution"] = resolution
	}
	if notice != "" {
		extra["storage_notice"] = notice
	}
	if public != "" {
		extra["public_url"] = public
	}
	for _, key := range fileOutput {
		if value, ok := output[key]; ok {
			extra[key] = value
		}
	}
	if usage := generation.Object(reply)["usage"]; usage != nil {
		extra["usage"] = usage
	}
	if len(notes) > 0 {
		extra["notes"] = notes
	}
	modality := "text"
	if edit {
		modality = "image"
	}
	call.Provider = xaiconfig.Name
	made := call.Made(image, modality, extra)
	if public != "" {
		if copied, err := job.Download(ctx, generation.Image, public, generation.Fetch{Prefix: "xai_" + model}); err == nil {
			made.Copy = copied
		} else {
			log.Debug().Str("url", public).Err(err).Msg("Failed to cache xAI stored image locally")
		}
	}
	return made
}
