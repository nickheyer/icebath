package generate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shape"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// inlineBudget is the total size limit in bytes for inline source image data URLs before downscaling.
const inlineBudget = 3_500_000

// imageModels returns FAL's image endpoints in FAL order, with cached schema facts populated for the active model.
func imageModels(ctx context.Context, cfg *config.Config) []generation.Model {
	rows, err := generation.Listed(ctx, cfg, modelList(cfg, generation.Image), false)
	if err != nil {
		log.Warn().Err(err).Msg("FAL's image models could not be listed")
	}
	return described(cfg, rows, inUse(cfg, generation.Image, rows)...)
}

// imageDefault returns the first text-to-image endpoint listed by FAL.
func imageDefault(ctx context.Context, cfg *config.Config) string {
	return imageDefaultAt(ctx, cfg, falconfig.Platform)
}

// imageDefaultAt returns the first text-to-image endpoint listed by FAL at platform.
func imageDefaultAt(ctx context.Context, cfg *config.Config, platform string) string {
	return generation.Default(ctx, cfg, modelListAt(cfg, generation.Image, platform), fromText(generation.Image))
}

// imageTakes returns supported capabilities, arguments, and upscale factors for the active image model.
func imageTakes(cfg *config.Config) generation.ImageTakes {
	ctx, cancel := context.WithTimeout(context.Background(), takesWait)
	defer cancel()
	var takes generation.ImageTakes
	if upscaler, in, ok := upscalerOf(ctx, cfg, generation.Image); ok {
		takes.Factors = in.Factors(shape.FactorCap(in, generation.Known(cfg, falconfig.Name, upscaler)))
		takes.Upscale = len(takes.Factors) > 0
	}
	m, rows, err := chosenModel(ctx, cfg, generation.Image, "")
	if err != nil {
		return takes
	}
	text := inputOf(ctx, cfg, m.ID)
	inputs, edit, editID := []shape.Input{text}, text, m.ID
	if m.Edit != "" {
		edit, editID = inputOf(ctx, cfg, m.Edit), m.Edit
		inputs = append(inputs, edit)
	}
	if edit.Edits() || !edit.Known() && m.Edit != "" {
		takes.Edits, takes.Style = true, edit.Style()
		takes.References = edit.Cap()
		if learned := generation.Known(cfg, falconfig.Name, lookup(rows, editID)).References; learned > 0 {
			takes.References = min(takes.References, learned)
		}
		if takes.References == 0 {
			takes.References = 1
		}
	}
	for _, in := range inputs {
		for _, control := range in.Controls() {
			if !slices.Contains(takes.Controls, control) {
				takes.Controls = append(takes.Controls, control)
			}
		}
	}
	takes.Arguments = shape.Arguments(inputs...)
	return takes
}

// missing returns the configuration error when no FAL API key is set, or "" if ready.
func missing(cfg *config.Config, kind generation.Kind) string {
	if ready(cfg) {
		return ""
	}
	if chosen := generation.Chosen(cfg, kind); chosen != "" {
		section := "image_gen"
		if kind == generation.Video {
			section = "video_gen"
		}
		return section + " is configured to use " + chosen + ", but FAL_KEY is not set. Set the FAL API key with /" +
			map[string]string{"image_gen": "images", "video_gen": "videos"}[section] + " or select another service there."
	}
	return strings.Join([]string{"Image generation is unavailable in this environment.", "", "Missing requirements:", "  - FAL_KEY environment variable is not set",
		"", "To enable image generation, do one of:", "  1. Get an API key at https://fal.ai and set FAL_KEY=<your-key>, or configure it with /images",
		"  2. Select another image service with /images"}, "\n")
}

// drawImage generates or edits an image via the FAL queue and saves the result locally.
func drawImage(ctx context.Context, job *generation.Job, request generation.ImageRequest) generation.Result {
	cfg := job.Config
	prompt := strings.TrimSpace(request.Prompt)
	aspect := strings.ToLower(strings.TrimSpace(request.Aspect))
	if !slices.Contains(generation.Aspects, aspect) {
		log.Warn().Msgf("Invalid aspect_ratio '%s', defaulting to '%s'", request.Aspect, generation.DefaultAspect)
		aspect = generation.DefaultAspect
	}
	call := generation.Call{Provider: falconfig.Name, Model: request.Model, Prompt: request.Prompt, Aspect: aspect}
	if prompt == "" {
		return call.Fail("Prompt is required and must be a non-empty string", "invalid_argument")
	}
	if why := missing(cfg, generation.Image); why != "" {
		return call.Fail(why, "auth_required")
	}
	m, rows, err := chosenModel(ctx, cfg, generation.Image, request.Model)
	if err != nil {
		return call.Fail(err.Error(), "model_unavailable")
	}
	sources := request.Sources(-1)
	target, why := endpointFor(ctx, cfg, rows, m, generation.Image, len(sources) > 0)
	if why != "" {
		call.Model = m.ID
		return call.Fail(why, "modality_unsupported")
	}
	call.Model = target.ID
	in := inputOf(ctx, cfg, target.ID)
	modality := "text"
	ask := shape.Ask{Prompt: prompt, Shape: aspect, Extra: maps.Clone(request.Controls)}
	if ask.Extra == nil {
		ask.Extra = map[string]any{}
	}
	maps.Copy(ask.Extra, request.Arguments)
	if len(sources) > 0 {
		modality = "image"
		most := in.Cap()
		if learned := generation.Known(cfg, falconfig.Name, target).References; learned > 0 {
			most = min(most, learned)
		}
		if most <= 0 {
			most = len(sources)
		}
		inlined, err := inline(job, sources[:min(len(sources), most)])
		if err != nil {
			return call.Fail("Could not read source image: "+err.Error(), "invalid_image_input")
		}
		ask.Images = inlined
		log.Info().Msgf("Editing image with %s, %s, prompt: %s", target.ID, strs.Count(len(inlined), "source image"), strs.Head(prompt, 80))
	} else {
		log.Info().Msgf("Generating image with %s, prompt: %s", target.ID, strs.Head(prompt, 80))
	}
	started := time.Now()
	result, _, err := submitted(ctx, cfg, target, in, ask, nil)
	if err != nil {
		return failed(call, err)
	}
	images := shape.Media(result["images"])
	if len(images) == 0 {
		images = shape.Media(result["image"])
	}
	if len(images) == 0 {
		return call.Fail("FAL API returned no images.", "empty_response")
	}
	generation.Timed(cfg, falconfig.Name, target.ID, time.Since(started))
	address, upscaled, factor, upscaler := images[0], false, 0, ""
	if request.Upscale != nil && *request.Upscale {
		up, used, by, err := enlarge(ctx, cfg, address, prompt)
		if errors.Is(err, errInterrupted) {
			return failed(call, err)
		}
		if up != "" {
			address, upscaled, factor, upscaler = up, true, by, used
		} else {
			log.Warn().Msg("Using original image as fallback (upscale failed)")
		}
	}
	extra := map[string]any{"upscaled": upscaled, "endpoint": target.ID}
	if upscaled {
		extra["upscale_factor"], extra["upscale_endpoint"] = factor, upscaler
	}
	embedded := strings.HasPrefix(address, "data:")
	if !embedded {
		extra["url"] = address
	}
	saved, err := job.Download(ctx, generation.Image, address, generation.Fetch{Prefix: "fal_" + target.ID})
	switch {
	case err != nil && embedded:
		return call.Fail(fmt.Sprintf("Could not save image to cache: %v", err), "io_error")
	case err != nil:
		log.Warn().Msgf("Failed to cache FAL image URL %s (%v), returning remote URL", address, err)
		saved = address
	}
	log.Info().Msgf("Generated %s via %s [%s]", strs.Count(len(images), "image"), target.ID, modality)
	return call.Made(saved, modality, extra)
}

// run submits a queue request and waits for completion, forwarding status updates to report if non-nil.
func run(ctx context.Context, cfg *config.Config, application string, arguments map[string]any, report func(status string)) (map[string]any,
	error) {
	h, err := submit(ctx, cfg, application, arguments)
	if err != nil {
		return nil, err
	}
	h.report = report
	return h.wait(ctx)
}

// submitted sends a request and retries once if a 4xx refusal teaches a new schema constraint.
func submitted(ctx context.Context, cfg *config.Config, endpoint generation.Model, in shape.Input, ask shape.Ask,
	report func(status string)) (map[string]any, map[string]any, error) {
	facts := func() generation.Model {
		known := generation.Known(cfg, falconfig.Name, endpoint)
		in.Fill(&known)
		return known
	}
	payload := in.Build(ask, facts())
	result, err := run(ctx, cfg, endpoint.ID, payload, report)
	var status *statusError
	if errors.As(err, &status) && status.Status >= 400 && status.Status < 500 && status.Status != 401 && status.Status != 403 &&
		status.Status != http.StatusTooManyRequests {
		if shape.Learn(cfg, falconfig.Name, endpoint.ID, in, payload, listing.Read(status.Status, status.Body)) {
			payload = in.Build(ask, facts())
			log.Info().Str("endpoint", endpoint.ID).Msg("FAL request refused, adjusted payload and retrying")
			result, err = run(ctx, cfg, endpoint.ID, payload, report)
		}
	}
	return result, payload, err
}

// failed maps a queue or request error to a failed generation.Result.
func failed(call generation.Call, err error) generation.Result {
	var status *statusError
	switch {
	case errors.Is(err, errInterrupted):
		return call.Fail("Image generation was canceled by the user, and the in-flight FAL job was abandoned.", "interrupted")
	case errors.As(err, &status) && status.Status == http.StatusTooManyRequests:
		return call.Fail(limited(call.Model, status), "rate_limited")
	case errors.As(err, &status):
		return call.Fail(fmt.Sprintf("FAL answered %d: %s", status.Status, status.Message), "api_error")
	case errors.Is(err, context.DeadlineExceeded):
		return call.Fail("FAL request timed out: "+err.Error(), "timeout")
	}
	return call.Fail("Error generating image: "+err.Error(), "api_error")
}

// limited explains a FAL rate limit that outlasted the retries, so the model retries later instead of switching models.
func limited(model string, status *statusError) string {
	hint := "no Retry-After was given"
	if status.After > 0 {
		hint = "retry after " + status.After.Round(time.Second).String()
	}
	return fmt.Sprintf("FAL rate-limited %s (HTTP 429, %s): %s. The model is available, so retry later instead of switching models.",
		strs.Filled(model, "the request"), hint, status.Message)
}

// inline converts source paths to data URLs, leaving remote URLs unchanged and downscaling if over inlineBudget.
func inline(job *generation.Job, sources []string) ([]string, error) {
	out := make([]string, len(sources))
	total, inlined := 0, 0
	for i, source := range sources {
		if generation.Remote(source) {
			out[i] = source
		} else {
			data, err := job.Local(source)
			if err != nil {
				return nil, err
			}
			kind := generation.Sniff(data)
			if kind == "" {
				return nil, &generation.Refusal{Text: "source is not a recognized image: " + source}
			}
			out[i] = generation.DataURL(kind, data)
		}
		if strings.HasPrefix(out[i], "data:") {
			total += len(out[i])
			inlined++
		}
	}
	if total <= inlineBudget {
		return out, nil
	}
	share := inlineBudget / inlined
	for i, u := range out {
		if strings.HasPrefix(u, "data:") && len(u) > share {
			out[i] = shrink(u, share)
		}
	}
	return out, nil
}

// enlarge upscales a generated image using the configured FAL upscaler, returning the new URL, upscaler ID, and factor.
func enlarge(ctx context.Context, cfg *config.Config, address, prompt string) (string, string, int, error) {
	upscaler, in, ok := upscalerOf(ctx, cfg, generation.Image)
	if !ok {
		log.Warn().Msg("FAL lists no image upscaler accepting a factor, keeping original resolution")
		return "", "", 0, nil
	}
	ask := shape.Ask{Prompt: prompt, Images: []string{address}}
	factor := 0
	if factors := in.Factors(shape.FactorCap(in, generation.Known(cfg, falconfig.Name, upscaler))); len(factors) > 0 {
		factor = factors[0]
		ask.Factor = &factor
	}
	log.Info().Msgf("Upscaling image with %s...", upscaler.ID)
	started := time.Now()
	result, _, err := submitted(ctx, cfg, upscaler, in, ask, nil)
	if errors.Is(err, errInterrupted) {
		return "", "", 0, err
	}
	if err != nil {
		log.Error().Msgf("Error upscaling image: %v", err)
		return "", "", 0, nil
	}
	up := append(shape.Media(result["image"]), shape.Media(result["images"])...)
	if len(up) == 0 {
		log.Error().Msg("Error upscaling image: the upscale reply has no url")
		return "", "", 0, nil
	}
	generation.Timed(cfg, falconfig.Name, upscaler.ID, time.Since(started))
	image := generation.Object(result["image"])
	log.Info().Msgf("Image upscaled successfully to %vx%v", unknown(image["width"]), unknown(image["height"]))
	return up[0], upscaler.ID, factor, nil
}

// unknown returns value, or "unknown" if nil.
func unknown(value any) any {
	if value == nil {
		return "unknown"
	}
	return value
}
