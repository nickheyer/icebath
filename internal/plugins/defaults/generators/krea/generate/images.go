package generate

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	kreaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// imageTakes returns what the model in use takes, as its schema states: the pictures it edits or styles on, its creative controls and its
// own arguments, and the factors Krea's image enhancer takes.
func imageTakes(cfg *config.Config) generation.ImageTakes {
	ctx, cancel := context.WithTimeout(context.Background(), takesWait)
	defer cancel()
	var takes generation.ImageTakes
	if enhancer, ok := enhancerOf(ctx, cfg, generation.Image); ok {
		in := shape.Read(enhancer.Schema)
		takes.Upscale, takes.Factors = true, in.Factors(shape.FactorCap(in, enhancer))
	}
	m, err := chosenModel(ctx, cfg, generation.Image, "")
	if err != nil {
		return takes
	}
	in := shape.Read(m.Schema)
	switch {
	case !in.Known():
		takes.Edits, takes.References = true, max(m.References, 1)
	case in.Edits():
		takes.Edits, takes.Style, takes.References = true, in.Style(), in.Cap()
		if m.References > 0 {
			takes.References = min(takes.References, m.References)
		}
	}
	takes.Controls = in.Controls()
	takes.Arguments = shape.Arguments(in)
	return takes
}

// draw submits, waits for, optionally enhances and keeps one Krea picture.
func draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: kreaconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	token := key(cfg)
	if token == "" {
		return generation.Call{Provider: kreaconfig.Name, Aspect: aspect}.Fail("KREA_API_KEY not set. The user gets a key at "+kreaconfig.KeyLink+
			" and sets it with /images.", "auth_required")
	}
	call := generation.Call{Provider: kreaconfig.Name, Model: request.Model, Prompt: prompt, Aspect: aspect}
	m, err := chosenModel(ctx, cfg, generation.Image, request.Model)
	if err != nil {
		return call.Fail(err.Error(), "model_unavailable")
	}
	call.Model = m.ID
	in := shape.Read(m.Schema)
	sources := strs.Unique(request.Sources(-1))
	if len(sources) > 0 && in.Known() && !in.Edits() {
		return call.Fail(fmt.Sprintf("%s does not take images. Leave out image_url for text-to-image, or the user picks a Krea model that edits "+
			"with /images.", cmpText(m.Title, m.ID)), "modality_unsupported")
	}
	if len(sources) == 0 && in.Known() && !in.Fits(shape.Ask{Prompt: prompt, Shape: aspect}) {
		return call.Fail(fmt.Sprintf("%s needs a source image. Pass image_url, or the user picks a Krea model that works from text with /images.",
			cmpText(m.Title, m.ID)), "modality_unsupported")
	}
	most := len(sources)
	if n := in.Cap(); n > 0 {
		most = min(most, n)
	}
	if m.References > 0 {
		most = min(most, m.References)
	}
	images, why, kind := inline(job, sources[:most])
	if why != "" {
		return call.Fail(why, kind)
	}
	ask := shape.Ask{Prompt: prompt, Shape: aspect, Images: images, Extra: maps.Clone(request.Controls)}
	if ask.Extra == nil {
		ask.Extra = map[string]any{}
	}
	maps.Copy(ask.Extra, request.Arguments)
	started := time.Now()
	reply, body, failure := submitted(ctx, cfg, token, m, ask)
	if failure != nil {
		return refused(call, failure, generation.Image)
	}
	id := generation.Text(reply, "job_id")
	if id == "" {
		return call.Fail("Krea submit response missing job_id", "invalid_response")
	}
	finished, failed := poll(ctx, cfg.Getenv, token, id, imageWait, func(text, kind string) generation.Result { return call.Fail(text, kind) })
	if failed != nil {
		return *failed
	}
	found, failed := outcome(finished, id, call)
	if failed != nil {
		return *failed
	}
	generation.Timed(cfg, kreaconfig.Name, m.ID, time.Since(started))
	extra := map[string]any{"job_id": id, "upscaled": false, "endpoint": m.ID}
	if upscaling(cfg, request.Upscale) {
		if enhanced, enhancer, factor := enhance(ctx, cfg, token, generation.Image, found, prompt, 0); enhanced != "" {
			found = enhanced
			extra["upscaled"], extra["upscale_factor"], extra["upscale_endpoint"] = true, factor, enhancer
		} else {
			log.Warn().Msg("The Krea enhance pass failed, so the image comes back at its own resolution")
		}
	}
	path, err := job.Download(ctx, generation.Image, found, generation.Fetch{Prefix: "krea_" + m.ID, Origin: kreaconfig.BaseURL})
	if err != nil {
		log.Warn().Msgf("The Krea image URL %s could not be cached (%s), so the bare URL is used", found, err)
		path = found
	}
	for _, name := range []string{in.Aspect(), in.Resolution()} {
		if value, ok := body[name]; ok && name != "" {
			extra["krea_"+name] = value
		}
	}
	if completed := generation.Text(finished, "completed_at"); completed != "" {
		extra["completed_at"] = completed
	}
	modality := "text"
	if len(images) > 0 {
		modality = "image"
	}
	return call.Made(path, modality, extra)
}

// upscaling reports whether the picture is enhanced: the call's choice, otherwise the image_gen.krea.upscale setting.
func upscaling(cfg *config.Config, asked *bool) bool {
	if asked != nil {
		return *asked
	}
	return cfg.GetString(kreaconfig.Upscale) == "true"
}

// upscaleImage enlarges a picture with Krea's image enhancer by the factor asked, and keeps the picture made in the cache.
func upscaleImage(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: kreaconfig.Name, Prompt: request.Prompt}
	token := key(cfg)
	if token == "" {
		return call.Fail("KREA_API_KEY not set. The user gets a key at "+kreaconfig.KeyLink+" and sets it with /images.", "auth_required")
	}
	images, why, kind := inline(job, []string{strings.TrimSpace(request.Image)})
	if why != "" {
		return call.Fail("Could not read source image: "+why, kind)
	}
	job.Report(-1, "Krea is upscaling the picture")
	found, enhancer, factor := enhance(ctx, cfg, token, generation.Image, images[0], strings.TrimSpace(request.Prompt), request.Factor)
	call.Model = enhancer
	if found == "" {
		return call.Fail("Krea's enhancer did not return a picture. The log has the reason.", "api_error")
	}
	job.Report(100, "Krea upscaled the picture")
	path, err := job.Download(ctx, generation.Image, found, generation.Fetch{Prefix: "krea_upscaled", Origin: kreaconfig.BaseURL})
	if err != nil {
		log.Warn().Msgf("The Krea image URL %s could not be cached (%s), so the bare URL is used", found, err)
		path = found
	}
	return call.Made(path, "image", map[string]any{"upscaled": true, "upscale_factor": factor, "endpoint": enhancer, "url": found})
}

func cmpText(first, second string) string {
	if strings.TrimSpace(first) != "" {
		return first
	}
	return second
}
