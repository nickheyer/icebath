package generate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// videoModels returns FAL's video endpoints in FAL order, with cached schema facts populated for the active model.
func videoModels(ctx context.Context, cfg *config.Config) []generation.Model {
	rows, err := generation.Listed(ctx, cfg, modelList(cfg, generation.Video), false)
	if err != nil {
		log.Warn().Err(err).Msg("FAL's video models could not be listed")
	}
	return described(cfg, rows, inUse(cfg, generation.Video, rows)...)
}

// videoDefault returns the first text-to-video endpoint listed by FAL.
func videoDefault(ctx context.Context, cfg *config.Config) string {
	return generation.Default(ctx, cfg, modelList(cfg, generation.Video), fromText(generation.Video))
}

// videoTakes returns supported capabilities, aspects, resolutions, and durations for the active video model.
func videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := context.WithTimeout(context.Background(), takesWait)
	defer cancel()
	var takes generation.VideoTakes
	_, _, takes.Upscale = upscalerOf(ctx, cfg, generation.Video)
	m, rows, err := chosenModel(ctx, cfg, generation.Video, "")
	if err != nil {
		return takes
	}
	main := inputOf(ctx, cfg, m.ID)
	facts := generation.Known(cfg, falconfig.Name, m)
	main.Fill(&facts)
	still, stillFacts := main, facts
	if m.Image != "" {
		partner := lookup(rows, m.Image)
		still, stillFacts = inputOf(ctx, cfg, partner.ID), generation.Known(cfg, falconfig.Name, partner)
		still.Fill(&stillFacts)
	}
	if text := textOf(m); text != "" || main.Fits(shape.Ask{Prompt: "-", Ratio: generation.DefaultVideoAspect}) {
		takes.Modalities = append(takes.Modalities, "text")
	}
	if m.Image != "" || main.Source() != "" {
		takes.Modalities = append(takes.Modalities, "image")
	}
	takes.Aspects, takes.Resolutions = facts.Aspects, facts.Resolutions
	takes.MinDuration, takes.MaxDuration = facts.MinDuration, facts.MaxDuration
	if len(facts.Durations) > 0 {
		takes.MinDuration, takes.MaxDuration = slices.Min(facts.Durations), slices.Max(facts.Durations)
	}
	takes.Audio, takes.Negative, takes.Seed = main.Audio() != "", main.Negative() != "", main.Seed() != ""
	if takes.References = still.ReferenceCap(); takes.References > 0 && stillFacts.References > 0 {
		takes.References = min(takes.References, stillFacts.References)
	}
	return takes
}

// videoOf extracts the video object and URL from a FAL result map.
func videoOf(result map[string]any) (map[string]any, string) {
	for _, key := range []string{"video", "videos"} {
		if found := shape.Media(result[key]); len(found) > 0 {
			return generation.Object(result[key]), found[0]
		}
	}
	return nil, ""
}

// makeVideo generates a video via the fitting FAL endpoint and optionally runs an upscale pass.
func makeVideo(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
	cfg := job.Config
	prompt := strings.TrimSpace(request.Prompt)
	call := generation.Call{Provider: falconfig.Name, Prompt: request.Prompt, Model: request.Model}
	if why := missing(cfg, generation.Video); why != "" {
		if generation.Chosen(cfg, generation.Video) == "" {
			why = "No FAL backend available. Set FAL_KEY, or configure the FAL API key with /videos."
		}
		return call.Fail(why, "auth_required")
	}
	if prompt == "" {
		return call.Fail("prompt is required.", "missing_prompt")
	}
	m, rows, err := chosenModel(ctx, cfg, generation.Video, request.Model)
	if err != nil {
		return call.Fail(err.Error(), "model_unavailable")
	}
	image := strings.TrimSpace(request.Image)
	target, why := endpointFor(ctx, cfg, rows, m, generation.Video, image != "")
	if why != "" {
		call.Model = m.ID
		return call.Fail(why, "modality_unsupported")
	}
	call.Model = target.ID
	in := inputOf(ctx, cfg, target.ID)
	modality := "text"
	ask := shape.Ask{Prompt: prompt, Ratio: request.Aspect, Resolution: request.Resolution, Duration: request.Duration, Negative: request.Negative,
		Audio: request.Audio, Seed: request.Seed, References: request.References}
	switch {
	case image != "":
		modality, ask.Images = "image", []string{image}
	case len(request.References) > 0 && in.References() != "":
		modality = "reference"
	case len(request.References) > 0:
		log.Warn().Str("endpoint", target.ID).Msg("FAL video endpoint does not accept reference images, ignoring them")
	}
	started := time.Now()
	result, arguments, err := submitted(ctx, cfg, target, in, ask, func(status string) {
		if status == "IN_QUEUE" {
			job.Report(-1, "Video queued at FAL")
			return
		}
		job.Report(-1, "FAL is generating the video")
	})
	call.Aspect = request.Aspect
	if err != nil {
		log.Warn().Msgf("FAL video gen failed (endpoint=%s): %v", target.ID, err)
		if errors.Is(err, errInterrupted) {
			return call.Fail("Video generation was canceled by the user, and the in-flight FAL job was abandoned.", "interrupted")
		}
		if status, ok := errors.AsType[*statusError](err); ok && status.Status == http.StatusTooManyRequests {
			return call.Fail(limited(call.Model, status), "rate_limited")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return call.Fail("FAL request timed out: "+err.Error(), "timeout")
		}
		return call.Fail(fmt.Sprintf("FAL video generation failed: %v", err), "api_error")
	}
	video, address := videoOf(result)
	if address == "" {
		call.Aspect = ""
		return call.Fail("FAL did not return a video URL in its response", "empty_response")
	}
	generation.Timed(cfg, falconfig.Name, target.ID, time.Since(started))
	extra := map[string]any{"endpoint": target.ID, "upscaled": false}
	keys := []string{"file_size", "content_type"}
	if request.Upscale != nil && *request.Upscale {
		up, upscaler, factor, err := enlargeVideo(ctx, job, address)
		if errors.Is(err, errInterrupted) || ctx.Err() != nil {
			return call.Fail("Video generation was canceled by the user, and the in-flight FAL job was abandoned.", "interrupted")
		}
		if up != "" {
			address, keys = up, []string{"content_type"}
			extra["upscaled"], extra["upscale_factor"], extra["upscale_endpoint"] = true, factor, upscaler
		} else {
			log.Warn().Msg("Video upscale pass failed, returning original resolution")
		}
	}
	for _, key := range keys {
		if value, ok := video[key]; ok && value != nil && value != "" {
			extra[key] = value
		}
	}
	if value, ok := arguments[in.Aspect()]; ok && in.Aspect() != "" {
		call.Aspect = shape.Text(value)
	} else {
		call.Aspect = ""
	}
	made := call.Made(address, modality, extra)
	if name := in.Duration(); name != "" {
		if seconds, ok := shape.Number(arguments[name]); ok {
			made.Duration = int(seconds)
		}
	}
	return made
}
