package generate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	kreaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/krea/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
)

// videoTakes returns what the video model in use takes, as its schema states, so the arguments of video_generate follow the model.
func videoTakes(cfg *config.Config) generation.VideoTakes {
	ctx, cancel := context.WithTimeout(context.Background(), takesWait)
	defer cancel()
	var takes generation.VideoTakes
	_, takes.Upscale = enhancerOf(ctx, cfg, generation.Video)
	m, err := chosenModel(ctx, cfg, generation.Video, "")
	if err != nil {
		return takes
	}
	in := shape.Read(m.Schema)
	if !in.Known() {
		takes.Modalities = []string{"text", "image"}
		return takes
	}
	takes.Modalities = modalities(in, generation.Video)
	takes.Aspects, takes.Resolutions = m.Aspects, m.Resolutions
	takes.MinDuration, takes.MaxDuration = m.MinDuration, m.MaxDuration
	if len(m.Durations) > 0 {
		takes.MinDuration, takes.MaxDuration = slices.Min(m.Durations), slices.Max(m.Durations)
	}
	takes.Audio, takes.Negative, takes.Seed = in.Audio() != "", in.Negative() != "", in.Seed() != ""
	if takes.References = in.ReferenceCap(); takes.References > 0 && m.References > 0 {
		takes.References = min(takes.References, m.References)
	}
	return takes
}

// makeVideo submits a video job to the model's endpoint, waits for it, and enhances the video when asked, the native video when that fails.
func makeVideo(ctx context.Context, job *generation.Job, request generation.VideoRequest) generation.Result {
	cfg := job.Config
	prompt := strings.TrimSpace(request.Prompt)
	call := generation.Call{Provider: kreaconfig.Name, Model: request.Model, Prompt: request.Prompt, Aspect: request.Aspect}
	token := key(cfg)
	if token == "" {
		return call.Fail("KREA_API_KEY not set. The user gets a key at "+kreaconfig.KeyLink+" and sets it with /videos.", "auth_required")
	}
	if prompt == "" {
		return call.Fail("prompt is required.", "missing_prompt")
	}
	m, err := chosenModel(ctx, cfg, generation.Video, request.Model)
	if err != nil {
		return call.Fail(err.Error(), "model_unavailable")
	}
	call.Model = m.ID
	in := shape.Read(m.Schema)
	image := strings.TrimSpace(request.Image)
	title := cmpText(m.Title, m.ID)
	ask := shape.Ask{Prompt: prompt, Ratio: request.Aspect, Resolution: request.Resolution, Duration: request.Duration, Negative: request.Negative,
		Audio: request.Audio, Seed: request.Seed}
	modality := "text"
	switch {
	case image != "" && in.Known() && in.Source() == "":
		return call.Fail(fmt.Sprintf("%s does not make videos from an image. Leave out image_url for text-to-video, or the user picks a Krea "+
			"model that animates images with /videos.", title), "modality_unsupported")
	case image == "" && in.Known() && !in.Fits(ask):
		return call.Fail(fmt.Sprintf("%s needs a source image. Pass image_url, or the user picks a Krea model that works from text with /videos.",
			title), "modality_unsupported")
	}
	sources := []string{}
	if image != "" {
		sources = append(sources, image)
	}
	inlined, why, kind := inline(job, append(sources, request.References...))
	if why != "" {
		return call.Fail(why, kind)
	}
	if image != "" {
		ask.Images, inlined = inlined[:1], inlined[1:]
		modality = "image"
	}
	if len(inlined) > 0 {
		if in.Known() && in.References() == "" {
			log.Warn().Str("endpoint", m.ID).Msg("A Krea video endpoint does not take reference images, so they were left out")
		} else {
			ask.References = inlined
			if modality == "text" {
				modality = "reference"
			}
		}
	}
	started := time.Now()
	job.Report(-1, "Krea is making the video")
	reply, body, failure := submitted(ctx, cfg, token, m, ask)
	if failure != nil {
		return refused(call, failure, generation.Video)
	}
	id := generation.Text(reply, "job_id")
	if id == "" {
		return call.Fail("Krea submit response missing job_id", "invalid_response")
	}
	finished, failed := poll(ctx, cfg.Getenv, token, id, videoWait, func(text, kind string) generation.Result { return call.Fail(text, kind) })
	if failed != nil {
		return *failed
	}
	found, failed := outcome(finished, id, call)
	if failed != nil {
		return *failed
	}
	generation.Timed(cfg, kreaconfig.Name, m.ID, time.Since(started))
	extra := map[string]any{"job_id": id, "endpoint": m.ID, "upscaled": false}
	if request.Upscale != nil && *request.Upscale {
		if enhanced, enhancer, factor := enhance(ctx, cfg, token, generation.Video, found, prompt, 0); enhanced != "" {
			found = enhanced
			extra["upscaled"], extra["upscale_endpoint"] = true, enhancer
			if factor > 0 {
				extra["upscale_factor"] = factor
			}
		} else {
			log.Warn().Msg("The Krea video enhance pass failed, so the video comes back at its own resolution")
		}
	}
	if name := in.Aspect(); name != "" {
		call.Aspect = shape.Text(body[name])
	} else if in.Known() {
		call.Aspect = ""
	}
	made := call.Made(found, modality, extra)
	if seconds, ok := shape.Number(body[in.Duration()]); ok && in.Duration() != "" {
		made.Duration = int(seconds)
	}
	return made
}
