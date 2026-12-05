package generate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/generation"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/generate/shape"
)

// upscaleInline is the size limit for a local picture sent inline to the upscaler. It is never shrunk first, because upscaling a shrunk
// picture would undo the shrink.
const upscaleInline = 20 << 20

// upscaleImage enlarges a picture with FAL's upscaler by the asked factor, reports the queue status to the watcher, and saves the new
// picture in the cache next to its FAL address.
func upscaleImage(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: falconfig.Name, Prompt: request.Prompt}
	if why := missing(cfg, generation.Image); why != "" {
		return call.Fail(why, "auth_required")
	}
	upscaler, in, ok := upscalerOf(ctx, cfg, generation.Image)
	if !ok {
		return call.Fail("FAL does not list an image upscaler that accepts a factor. The user can set the FAL upscale model with /images.",
			"modality_unsupported")
	}
	call.Model = upscaler.ID
	source := strings.TrimSpace(request.Image)
	if !generation.Remote(source) {
		data, err := job.Local(source)
		if err != nil {
			return call.Fail("Could not read source image: "+err.Error(), "invalid_image_input")
		}
		kind := generation.Sniff(data)
		switch {
		case kind == "":
			return call.Fail("Could not read source image: source is not a recognized image: "+request.Image, "invalid_image_input")
		case len(data) > upscaleInline:
			return call.Fail(fmt.Sprintf("The picture is over the %d MB limit for pictures sent to FAL's upscaler from this computer. "+
				"Upscale it from a public address instead.", upscaleInline>>20), "invalid_image_input")
		}
		source = generation.DataURL(kind, data)
	}
	ask := shape.Ask{Prompt: strings.TrimSpace(request.Prompt), Images: []string{source}}
	factor := request.Factor
	if factor == 0 {
		if factors := in.Factors(shape.FactorCap(in, generation.Known(cfg, falconfig.Name, upscaler))); len(factors) > 0 {
			factor = factors[0]
		}
	}
	if factor > 0 {
		ask.Factor = &factor
	}
	log.Info().Msgf("Upscaling image %dx with %s...", factor, upscaler.ID)
	job.Report(-1, "FAL is upscaling the picture")
	started := time.Now()
	result, _, err := submitted(ctx, cfg, upscaler, in, ask, func(status string) { job.Report(-1, status) })
	if err != nil {
		return failed(call, err)
	}
	found := append(shape.Media(result["image"]), shape.Media(result["images"])...)
	if len(found) == 0 {
		return call.Fail("FAL's upscaler answered with no picture.", "empty_response")
	}
	generation.Timed(cfg, falconfig.Name, upscaler.ID, time.Since(started))
	address := found[0]
	image := generation.Object(result["image"])
	job.Report(100, "FAL upscaled the picture")
	extra := map[string]any{"upscaled": true, "upscale_factor": factor, "endpoint": upscaler.ID, "width": image["width"], "height": image["height"]}
	embedded := strings.HasPrefix(address, "data:")
	if !embedded {
		extra["url"] = address
	}
	saved, err := job.Download(ctx, generation.Image, address, generation.Fetch{Prefix: "fal_upscaled"})
	switch {
	case err != nil && embedded:
		return call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
	case err != nil:
		log.Warn().Msgf("The FAL image URL %s could not be cached (%v), so the bare URL is used", address, err)
		saved = address
	}
	log.Info().Msgf("Image upscaled successfully to %vx%v", unknown(image["width"]), unknown(image["height"]))
	return call.Made(saved, "image", extra)
}

// enlargeVideo runs a finished video through FAL's video upscaler by its first factor, and returns the new address, the upscaler and the
// factor. The address is empty when the pass failed.
func enlargeVideo(ctx context.Context, job *generation.Job, address string) (string, string, int) {
	cfg := job.Config
	upscaler, in, ok := upscalerOf(ctx, cfg, generation.Video)
	if !ok {
		log.Warn().Msg("FAL does not list a video upscaler that fits, so the video keeps its own resolution")
		return "", "", 0
	}
	ask := shape.Ask{Video: address}
	factor := 0
	if factors := in.Factors(shape.FactorCap(in, generation.Known(cfg, falconfig.Name, upscaler))); len(factors) > 0 {
		factor = factors[0]
		ask.Factor = &factor
	}
	log.Info().Msgf("Upscaling video with %s...", upscaler.ID)
	job.Report(-1, "FAL is upscaling the video")
	started := time.Now()
	result, _, err := submitted(ctx, cfg, upscaler, in, ask, nil)
	if err != nil {
		log.Warn().Msgf("Video upscale failed: %v", err)
		return "", "", 0
	}
	_, found := videoOf(result)
	if found == "" {
		log.Warn().Msg("A video upscale result did not include a URL")
		return "", "", 0
	}
	generation.Timed(cfg, falconfig.Name, upscaler.ID, time.Since(started))
	return found, upscaler.ID, factor
}
