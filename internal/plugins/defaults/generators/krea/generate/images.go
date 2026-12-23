package generate

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	kreaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// imageTakes returns supported edit capabilities, controls, arguments, and upscale factors from the active model schema.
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

// draw generates an image via Krea, optionally upscales it, and saves the result locally.
func draw(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt, aspect := strings.TrimSpace(request.Prompt), generation.Aspect(request.Aspect)
	if prompt == "" {
		return generation.Call{Provider: kreaconfig.Name, Aspect: aspect}.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	token := key(cfg)
	if token == "" {
		return generation.Call{Provider: kreaconfig.Name, Aspect: aspect}.Fail("KREA_API_KEY is not set. Create a key at "+kreaconfig.KeyLink+
			" and configure it with /images.", "auth_required")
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
		return call.Fail(fmt.Sprintf("%s does not accept input images. Omit image_url for text-to-image, or select an image-editing Krea model "+
			"with /images.", cmpText(m.Title, m.ID)), "modality_unsupported")
	}
	if len(sources) == 0 && in.Known() && !in.Fits(shape.Ask{Prompt: prompt, Shape: aspect}) {
		return call.Fail(fmt.Sprintf("%s requires a source image. Provide image_url, or select a text-to-image Krea model with /images.",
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
	finished, failed := poll(ctx, cfg, token, id, imageWait, func(text, kind string) generation.Result { return call.Fail(text, kind) })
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
		enhanced, enhancer, factor := enhance(ctx, cfg, token, generation.Image, found, prompt, 0)
		if ctx.Err() != nil {
			return call.Fail("Krea enhance stopped: "+ctx.Err().Error(), "interrupted")
		}
		if enhanced != "" {
			found = enhanced
			extra["upscaled"], extra["upscale_factor"], extra["upscale_endpoint"] = true, factor, enhancer
		} else {
			log.Warn().Msg("Krea enhance pass failed, returning image at original resolution")
		}
	}
	path, err := job.Download(ctx, generation.Image, found, generation.Fetch{Prefix: "krea_" + m.ID, Origin: base(cfg)})
	if err != nil {
		log.Warn().Msgf("Failed to cache Krea image URL %s (%s), returning raw URL", found, err)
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

// upscaling reports whether to run the enhancer, preferring the request flag over the config setting.
func upscaling(cfg *config.Config, asked *bool) bool {
	if asked != nil {
		return *asked
	}
	return cfg.GetString(kreaconfig.Upscale) == "true"
}

// upscaleImage enlarges an image using Krea's enhancer and saves the result locally.
func upscaleImage(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: kreaconfig.Name, Prompt: request.Prompt}
	token := key(cfg)
	if token == "" {
		return call.Fail("KREA_API_KEY is not set. Create a key at "+kreaconfig.KeyLink+" and configure it with /images.", "auth_required")
	}
	images, why, kind := inline(job, []string{strings.TrimSpace(request.Image)})
	if why != "" {
		return call.Fail("Could not read source image: "+why, kind)
	}
	job.Report(-1, "Upscaling image with Krea")
	found, enhancer, factor := enhance(ctx, cfg, token, generation.Image, images[0], strings.TrimSpace(request.Prompt), request.Factor)
	call.Model = enhancer
	if found == "" {
		return call.Fail("Krea enhancer did not return an image. Check logs for details.", "api_error")
	}
	job.Report(100, "Krea image upscale complete")
	path, err := job.Download(ctx, generation.Image, found, generation.Fetch{Prefix: "krea_upscaled", Origin: base(cfg)})
	if err != nil {
		log.Warn().Msgf("Failed to cache Krea image URL %s (%s), returning raw URL", found, err)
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
