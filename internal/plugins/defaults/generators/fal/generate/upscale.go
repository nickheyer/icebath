package generate

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/generation"
	falconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// Factors the Clarity upscaler enlarges a picture by, of the 1 to 4 its upscale_factor takes as its schema states it
// (https://fal.ai/api/openapi/queue/openapi.json?endpoint_id=fal-ai/clarity-upscaler), 2 its own default
var upscaleFactors = []int{2, 3, 4}

// Most bytes of a picture of this machine handed to the upscaler inline, which is never shrunk first, as an upscale of a shrunk picture
// would undo itself
const upscaleInline = 20 << 20

// Enlarges a picture with FAL's Clarity upscaler by the factor asked, how it stands in FAL's queue told to whoever watches, and keeps the
// picture made in the cache with its FAL address beside it
func upscaleImage(ctx context.Context, job *generation.Job, request generation.UpscaleRequest) generation.Result {
	cfg := job.Config
	call := generation.Call{Provider: falconfig.Name, Model: upscaler, Prompt: request.Prompt}
	if why := missing(cfg, generation.Image); why != "" {
		return call.Fail(why, "auth_required")
	}
	factor := cmp.Or(request.Factor, upscaleFactor)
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
			return call.Fail(fmt.Sprintf("The picture is larger than %d MB, the most FAL's upscaler is handed from this computer. Upscale it "+
				"from a public address instead.", upscaleInline>>20), "invalid_image_input")
		}
		source = generation.DataURL(kind, data)
	}
	arguments := maps.Clone(upscalerSettings)
	arguments["image_url"], arguments["upscale_factor"] = source, factor
	arguments["prompt"] = upscalerPrompt
	if prompt := strings.TrimSpace(request.Prompt); prompt != "" {
		arguments["prompt"] = upscalerPrompt + ", " + prompt
	}
	log.Info().Msgf("Upscaling image %dx with Clarity Upscaler...", factor)
	job.Report(-1, "FAL is upscaling the picture")
	result, err := run(ctx, cfg, upscaler, arguments, func(status string) { job.Report(-1, status) })
	if err != nil {
		return failed(call, err)
	}
	image, _ := result["image"].(map[string]any)
	address, _ := image["url"].(string)
	if address == "" {
		return call.Fail("FAL's upscaler answered with no picture.", "empty_response")
	}
	job.Report(100, "FAL upscaled the picture")
	extra := map[string]any{"upscaled": true, "upscale_factor": factor, "endpoint": upscaler, "width": image["width"], "height": image["height"]}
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
