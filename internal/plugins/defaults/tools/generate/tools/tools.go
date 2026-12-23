package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tool names registered by the generate plugin.
const (
	Image   = "image_generate"
	Upscale = "image_upscale"
	Video   = generation.VideoTool
)

// Maximum duration for video generation calls including polling and download.
const videoTimeout = 20 * time.Minute

// Maximum duration for image upscale calls.
const upscaleTimeout = 10 * time.Minute

// Auxiliary task name for tracking image generation usage.
const task = "image_generation"

type registrant struct {
	services *generation.Generation
	terminal *terminal.Terminal
	journal  *tools.Journal
	// Tool registry used to enforce file read guards on local media inputs.
	guard *tools.Registry
}

// Tool group headings (videos is shared with xAI video tools).
const (
	images = "Images"
	videos = "Videos"
)

// Register adds the generation tools; journal is shared with the GenerateService so client requests land in the same debug log.
func Register(registry *tools.Registry, services *generation.Generation, t *terminal.Terminal, journal *tools.Journal) {
	registry.Register(&registrant{services: services, terminal: t, journal: journal, guard: registry})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name: Image, Toolset: "image_gen", Title: "Image", About: "Generate an image from a description", Group: images, Icon: tools.IconWrite,
			Subject: "prompt", ViewKind: tools.ViewMediaImage, Returns: generation.Returned("image"),
			Schema:  imageSchema(),
			Dynamic: r.imageSchema,
			// Source images, the upscale pass and creative controls are advertised only for services that take them.
			Accepts: slices.Concat([]string{"image_url", "reference_image_urls", "upscale"}, generation.Controls),
			Handler: r.image,
			Check:   func(env *tools.Env) bool { return r.ready(env.Config, generation.Image) },
			Lacks:   func(*tools.Env) string { return "Requires a configured image service." },
			// Allow parallel calls up to the configured concurrency limit.
			Parallel:  true,
			Unfocused: true,
			Workers: func(env *tools.Env) int {
				return env.Config.GetInt(generationconfig.ImageParallel)
			},
			Search: tools.Rare,
			// Results render as image cards, so keep the full payload.
			Preview: tools.Preview{Whole: true},
		},
		{
			Name: Upscale, Toolset: "image_gen", Title: "Upscale", About: "Upscale an image for higher resolution", Group: images,
			Icon: tools.IconWrite, Subject: "image_url", ViewKind: tools.ViewMediaImage, Returns: generation.Returned("image"),
			Schema:    upscaleSchema(nil),
			Dynamic:   r.upscaleSchema,
			Handler:   r.upscale,
			Check:     r.upscaleOffered,
			Lacks:     func(*tools.Env) string { return "Requires a configured image service that supports upscaling." },
			Unfocused: true,
			Timeout:   upscaleTimeout,
			Search:    tools.Rare,
			// Results render as image cards, so keep the full payload.
			Preview: tools.Preview{Whole: true},
		},
		{
			Name: Video, Toolset: "video_gen", Title: "Video", About: "Generate a video from a description or image", Group: videos,
			Icon: tools.IconWrite, Subject: "prompt", ViewKind: tools.ViewMediaVideo, Returns: generation.Returned("video"),
			Schema:  videoSchema(),
			Dynamic: r.videoSchema,
			// Edit and extend arguments are refused by the handler with guidance; the rest are advertised only for services that take them.
			Accepts:   []string{"operation", "video_url", "image_url", "reference_image_urls", "negative_prompt", "audio", "seed", "upscale"},
			Handler:   r.video,
			Check:     r.videoOffered,
			Lacks:     func(*tools.Env) string { return "Requires a configured video service." },
			Unfocused: true,
			Timeout:   videoTimeout,
			// Results render as video cards, so keep the full payload.
			Preview: tools.Preview{Whole: true},
		},
	}
}

// ready reports whether the active service for kind is configured.
func (r *registrant) ready(cfg *config.Config, kind generation.Kind) bool {
	return r.services.Ready(cfg, kind)
}

// videoOffered reports whether video generation is enabled and its active service is configured.
func (r *registrant) videoOffered(env *tools.Env) bool {
	return generation.On(env.Config, generation.Video) && r.ready(env.Config, generation.Video)
}

func (r *registrant) imageSchema(env *tools.Env) map[string]any {
	service, err := r.services.Active(env.Config, generation.Image)
	if err != nil {
		return nil
	}
	return imageSchemaFor(service.Images.Takes(env.Config))
}

func (r *registrant) videoSchema(env *tools.Env) map[string]any {
	cfg := env.Config
	service, err := r.services.Active(cfg, generation.Video)
	if err != nil {
		return tools.Schema(videoDescription+"\n\nNo video backend is available. Calls will return an error until the user picks a video backend with /videos.", []string{"prompt"},
			map[string]any{"prompt": videoProperties()["prompt"]})
	}
	videos := service.Videos
	model := service.Model(cfg, generation.Video)
	if model == "" {
		model = videos.Default(context.Background(), cfg)
	}
	var meta *generation.Model
	for _, m := range videos.Models(context.Background(), cfg) {
		if m.ID == model {
			meta = &m
			break
		}
	}
	return videoSchemaFor(videos.Takes(cfg), meta)
}

// job constructs a generation.Job wired with file guards, progress callbacks, and usage tracking.
func (r *registrant) job(call *tools.Call) *generation.Job {
	cfg := call.Env.Config
	j := &generation.Job{Config: cfg, Guard: func(path string) string { return r.guard.Unreadable(cfg, path) }, Progress: call.Progress}
	if aux := call.Env.Aux; aux != nil && aux.Used != nil {
		j.Used = func(route provider.Route, usage provider.Usage) { aux.Used(task, route, usage) }
	}
	return j
}

// text returns args[name] as a string, or "" when nil.
func text(args map[string]any, name string) string {
	switch value := args[name].(type) {
	case nil:
		return ""
	case string:
		return value
	default:
		return fmt.Sprint(value)
	}
}

// texts normalizes a string or string slice argument into trimmed non-empty strings.
func texts(value any) []string {
	var out []string
	switch v := value.(type) {
	case string:
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

// flag parses a boolean or boolean-like string argument, returning nil otherwise.
func flag(value any) *bool {
	var on bool
	switch v := value.(type) {
	case bool:
		on = v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			on = true
		case "false", "0", "no", "off":
		default:
			return nil
		}
	default:
		return nil
	}
	return &on
}

// failure formats a pre-dispatch error envelope for kind.
func failure(kind generation.Kind, text, errorType, service string) string {
	return tools.JSON(generation.Call{Provider: service}.Fail(text, errorType).Envelope(kind))
}

// image executes image_generate with source confinement, schema validation, and journaling.
func (r *registrant) image(ctx context.Context, call *tools.Call) string {
	cfg, args := call.Env.Config, call.Args
	prompt := text(args, "prompt")
	if strings.TrimSpace(prompt) == "" {
		return tools.ErrorResult(errors.New("prompt is required for image generation"))
	}
	aspect := generation.DefaultAspect
	if value, ok := args["aspect_ratio"].(string); ok {
		aspect = value
	}
	sources := append(texts(args["image_url"]), texts(args["reference_image_urls"])...)
	confined, err := r.confine(ctx, call, sources)
	var refused *refusal
	if errors.As(err, &refused) {
		return tools.JSON(map[string]any{"success": false, "image": nil, "error": "Could not read source image: " + refused.text, "error_type": refused.kind})
	}
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("Tool execution failed: %v", err))
	}
	request := generation.ImageRequest{Prompt: prompt, Aspect: aspect}
	if len(texts(args["image_url"])) > 0 {
		request.Image, confined = confined[0], confined[1:]
	}
	request.References = confined
	if on, ok := args["upscale"].(bool); ok {
		request.Upscale = &on
	}
	started := time.Now()
	drawn := r.services.Draw(ctx, r.job(call), request, args)
	result, request := drawn.Result, drawn.Request
	envelope := result.Envelope(generation.Image)
	generated := 0
	if result.OK {
		generated = 1
	}
	call.Note("generation_time", time.Since(started).Seconds())
	call.Note("success", result.OK)
	call.Note("images_generated", generated)
	if result.OK {
		kept := cmp.Or(result.Copy, result.Media)
		r.shown(call, envelope, "image", kept)
		r.made(call, kept)
		described(envelope, kept)
		call.Display = tools.ThumbnailFile(kept)
		log.Info().Msgf("Generated image via %s (%s) in %.1fs", result.Provider, result.Model, time.Since(started).Seconds())
	} else {
		log.Error().Msg("Error generating image: " + result.Error)
	}
	r.journal.Record(cfg, generationconfig.ImageDebug, Image, map[string]any{"provider": result.Provider, "model": result.Model, "success": result.OK,
		"error": strs.Nullable(result.Error), "generation_time": time.Since(started).Seconds(),
		"parameters": map[string]any{"prompt": prompt, "aspect_ratio": aspect, "modality": result.Modality, "source_images": len(sources), "upscale": request.Upscale,
			"controls": request.Controls, "arguments": request.Arguments}})
	return tools.JSON(envelope)
}

// upscaleOffered reports whether the active image service is ready and supports upscaling.
func (r *registrant) upscaleOffered(env *tools.Env) bool {
	service, err := r.services.Active(env.Config, generation.Image)
	return err == nil && service.Images.Upscale != nil && len(service.Images.Takes(env.Config).Factors) > 0
}

func (r *registrant) upscaleSchema(env *tools.Env) map[string]any {
	service, err := r.services.Active(env.Config, generation.Image)
	if err != nil || service.Images.Upscale == nil {
		return nil
	}
	return upscaleSchema(service.Images.Takes(env.Config).Factors)
}

// upscale executes image_upscale with source confinement, factor validation, and thumbnail output.
func (r *registrant) upscale(ctx context.Context, call *tools.Call) string {
	cfg, args := call.Env.Config, call.Args
	source := strings.TrimSpace(text(args, "image_url"))
	if source == "" {
		return tools.ErrorResult(errors.New("image_url is required"))
	}
	confined, err := r.confine(ctx, call, []string{source})
	var refused *refusal
	if errors.As(err, &refused) {
		return tools.JSON(map[string]any{"success": false, "image": nil, "error": "Could not read source image: " + refused.text, "error_type": refused.kind})
	}
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("Tool execution failed: %v", err))
	}
	service, err := r.services.Active(cfg, generation.Image)
	if err != nil {
		return failure(generation.Image, err.Error(), generation.ActiveErrorType(err), generation.Chosen(cfg, generation.Image))
	}
	if service.Images.Upscale == nil {
		return failure(generation.Image, service.Title+" does not support image upscaling. Configure an upscaling service with /images.", "modality_unsupported",
			service.Name)
	}
	asked := 0
	if value, ok := args["factor"]; ok && value != nil {
		whole := generation.Whole(value)
		if whole == nil {
			return tools.ErrorResult(fmt.Errorf("factor must be a whole number, got %v", value))
		}
		asked = *whole
	}
	factor, err := service.Images.Takes(cfg).Factor(service.Title, asked)
	if err != nil {
		return failure(generation.Image, err.Error(), "invalid_request", service.Name)
	}
	started := time.Now()
	result := service.Images.Upscale(ctx, r.job(call), generation.UpscaleRequest{Image: confined[0], Factor: factor,
		Prompt: strings.TrimSpace(text(args, "prompt")), Model: service.Model(cfg, generation.Image)})
	if result.Provider == "" {
		result.Provider = service.Name
	}
	envelope := result.Envelope(generation.Image)
	if result.OK {
		kept := cmp.Or(result.Copy, result.Media)
		r.shown(call, envelope, "image", kept)
		r.made(call, kept)
		described(envelope, kept)
		call.Display = tools.ThumbnailFile(kept)
		log.Info().Msgf("Upscaled image %dx via %s in %.1fs", factor, result.Provider, time.Since(started).Seconds())
	} else {
		log.Error().Msg("Error upscaling image: " + result.Error)
	}
	r.journal.Record(cfg, generationconfig.ImageDebug, Upscale, map[string]any{"provider": result.Provider, "model": result.Model, "success": result.OK,
		"error": strs.Nullable(result.Error), "generation_time": time.Since(started).Seconds(), "parameters": map[string]any{"factor": factor}})
	return tools.JSON(envelope)
}

// shown records host and sandbox-visible paths in envelope when they differ.
func (r *registrant) shown(call *tools.Call, envelope map[string]any, field, media string) {
	if call.Env.Visible == nil || !filepath.IsAbs(media) {
		return
	}
	if visible := call.Env.Visible(media); visible != "" && visible != media {
		envelope["host_"+field], envelope["agent_visible_"+field] = media, visible
	}
}

// made records media, a generated file kept on this computer, as made for the person, so a chat sends it when the reply does not. A
// result that is only an address elsewhere is no file to send.
func (r *registrant) made(call *tools.Call, media string) {
	if filepath.IsAbs(media) {
		call.Made = append(call.Made, media)
	}
}

// video executes video_generate for text-, image-, or reference-to-video generation.
func (r *registrant) video(ctx context.Context, call *tools.Call) string {
	cfg, args := call.Env.Config, call.Args
	for _, name := range []string{"prompt", "image_url", "aspect_ratio", "resolution", "negative_prompt", "model"} {
		if value, ok := args[name]; ok && value != nil && value != "" {
			if _, isText := value.(string); !isText {
				return tools.ErrorResult(fmt.Errorf("Tool execution failed: %s must be text, got %T", name, value))
			}
		}
	}
	prompt := strings.TrimSpace(text(args, "prompt"))
	image := strings.TrimSpace(text(args, "image_url"))
	sources := append(texts(image), texts(args["reference_image_urls"])...)
	confined, err := r.confine(ctx, call, sources)
	var refused *refusal
	if errors.As(err, &refused) {
		return tools.JSON(map[string]any{"success": false, "video": nil, "error": "Could not read source image: " + refused.text, "error_type": refused.kind})
	}
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("Tool execution failed: %v", err))
	}
	request := generation.VideoRequest{Prompt: prompt, Duration: generation.Whole(args["duration"]),
		Aspect:     strings.TrimSpace(text(args, "aspect_ratio")),
		Resolution: strings.TrimSpace(text(args, "resolution")), Negative: strings.TrimSpace(text(args, "negative_prompt")), Audio: flag(args["audio"]),
		Seed: generation.Whole(args["seed"]), Upscale: flag(args["upscale"])}
	if _, ok := args["duration"].(bool); ok {
		request.Duration = nil
	}
	if image != "" {
		request.Image, confined = confined[0], confined[1:]
	}
	request.References = confined
	if request.Aspect == "" {
		request.Aspect = generation.DefaultVideoAspect
	}
	if request.Resolution == "" {
		request.Resolution = generation.DefaultVideoResolution
	}
	if prompt == "" {
		return tools.ErrorResult(errors.New("prompt is required for video generation"))
	}
	_, operation := args["operation"]
	_, address := args["video_url"]
	if operation || address {
		return tools.ErrorResult(errors.New("video_generate only supports text-to-video, image-to-video, and reference-to-video. Use a provider-specific " +
			"tool for video edit/extend"))
	}
	service, err := r.services.Active(cfg, generation.Video)
	if err != nil {
		providerName := ""
		if unregistered, ok := errors.AsType[*generation.Unregistered](err); ok {
			providerName = unregistered.Name
		} else if unconfigured, ok := errors.AsType[*generation.Unconfigured](err); ok {
			providerName = unconfigured.Service.Name
		}
		return failure(generation.Video, err.Error(), generation.ActiveErrorType(err), providerName)
	}
	model, err := service.ResolveModel(ctx, cfg, generation.Video, "", args)
	if err != nil {
		return failure(generation.Video, err.Error(), "invalid_request", service.Name)
	}
	request.Model = model
	result := service.Videos.Generate(ctx, r.job(call), request)
	if result.Provider == "" {
		result.Provider = service.Name
	}
	if result.Model == "" {
		result.Model = request.Model
	}
	envelope := result.Envelope(generation.Video)
	if result.OK {
		kept := cmp.Or(result.Copy, result.Media)
		r.shown(call, envelope, "video", kept)
		r.made(call, kept)
		described(envelope, kept)
	} else {
		log.Warn().Msgf("video_gen provider '%s' failed: %s", service.Name, result.Error)
	}
	return tools.JSON(envelope)
}

// Groups returns tool groups for Images and Videos settings areas.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{
		{
			Title: images,
			Order: 90,
			Link: &tools.GroupLink{
				ConfigSection: generationconfig.ImageKey,
				Label:         "Images",
				Guidance:      "Choose the image service and its model with /images.",
				SlashCommand:  "images",
			},
		},
		{
			Title: videos,
			Order: 95,
			Link: &tools.GroupLink{
				ConfigSection: generationconfig.VideoKey,
				Label:         "Videos",
				Guidance:      "Turn video generation on or off, and choose the video service and its model, with /videos.",
				SlashCommand:  "videos",
			},
		},
	}
}
