package generate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	imageLimit = 120 * time.Second
	noKey      = "No xAI credentials found. Connect xAI or xAI OAuth (SuperGrok / Premium+) with /providers, or set XAI_API_KEY."
)

// ratios maps each picture shape to the aspect ratio asked of xAI before its listing or a refusal states the ratios a model takes.
var ratios = map[string]string{"landscape": "16:9", "square": "1:1", "portrait": "9:16"}

// rawBody returns a failed reply's whole body, so that a refusal's fields are read.
func rawBody(_ int, body []byte) string { return string(body) }

// post posts to xAI. A refused Grok sign-in is renewed, and the request is posted again with it.
func (s *Services) post(ctx context.Context, cfg *config.Config, bearer web.XAI, endpoint string, payload map[string]any, limit time.Duration) (any, *generation.Failure) {
	reply, failure := generation.Post(ctx, cfg.Getenv, endpoint, headers(bearer.Key), payload, limit, limit, "xAI", rawBody)
	if failure == nil || failure.Status != 401 || bearer.Source != web.XAIOAuth {
		return reply, failure
	}
	if web.RenewXAI(ctx, s.providers, s.creds, cfg) != nil {
		return reply, failure
	}
	renewed, ok := s.bearer(ctx, cfg)
	if !ok {
		return reply, failure
	}
	return generation.Post(ctx, cfg.Getenv, strings.Replace(endpoint, bearer.BaseURL, renewed.BaseURL, 1), headers(renewed.Key), payload, limit,
		limit, "xAI", rawBody)
}

// fileExists reports whether the path is a regular local file, with ~ expanded.
func fileExists(path string) bool {
	return fsx.IsFile(fsx.ExpandHome(strings.TrimSpace(path)))
}

// field returns an edit's image field: a URL or data URL directly, a local file inlined as a data URL.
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

// draw draws through images/generations, or edits through images/edits, and keeps the picture in xAI storage with a public link when it is
// on, otherwise in the cache. An edit goes to the first listed model that takes pictures when the chosen one states it does not. The
// request is sent the plain way, and a refusal that says how to shape it is kept for the model and the request sent once more.
func (s *Services) draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	bearer, ok := s.bearer(ctx, cfg)
	source := strings.TrimSpace(bearer.Source)
	if source == "" {
		source = xaiconfig.Name
	}
	aspect := generation.Aspect(request.Aspect)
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
		if generation.Remote(ref) || fileExists(ref) {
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
			ratio := ratios[aspect]
			payload["aspect_ratio"] = strs.Filled(generation.Nearest(ratio, known.Aspects), ratio)
			if resolution := strings.TrimSpace(cfg.GetString(xaiconfig.Resolution)); resolution != "" {
				if len(known.Resolutions) == 0 || slices.Contains(known.Resolutions, resolution) {
					payload["resolution"] = resolution
				} else {
					notes = append(notes, fmt.Sprintf("resolution '%s' is not accepted by this model (it accepts %s), so the model's default was used",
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
			log.Debug().Str("url", public).Err(err).Msg("xAI stored image could not be kept in the cache")
		}
	}
	return made
}
