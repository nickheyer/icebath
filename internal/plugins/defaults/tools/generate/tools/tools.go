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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The tools, by name
const (
	Image   = "image_generate"
	Upscale = "image_upscale"
	Video   = generation.VideoTool
)

// Longest a video call may take: the services wait up to fifteen minutes on a job, then download it
const videoTimeout = 20 * time.Minute

// Longest an upscale may take: a service may queue it for minutes
const upscaleTimeout = 10 * time.Minute

// Helper task the tokens image calls take are counted under
const task = "image_generation"

type registrant struct {
	services *generation.Generation
	terminal *terminal.Terminal
	journal  *tools.Journal
	// Tools whose guards refuse the files a model may not hand a service, such as credential stores
	guard *tools.Registry
}

// Groups of the tools that make images and videos, the second shared by the video tools of the xAI plugin
const (
	images = "Images"
	videos = "Videos"
)

func Register(registry *tools.Registry, services *generation.Generation, t *terminal.Terminal) {
	registry.Register(&registrant{services: services, terminal: t, journal: &tools.Journal{Name: "image_tools"}, guard: registry})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name: Image, Toolset: "image_gen", Title: "Image", About: "Make an image from a description", Group: images, Icon: tools.IconWrite,
			Subject: "prompt",
			Schema:  imageSchema(),
			Dynamic: r.imageSchema,
			Handler: r.image,
			Check:   func(env *tools.Env) bool { return r.ready(env.Config, generation.Image) },
			Lacks:   func(*tools.Env) string { return "It needs an image service that is set up." },
			// Calls of one reply draw at the same time, as many as the setting lets through
			Parallel:  true,
			Unfocused: true,
			Workers: func(env *tools.Env) int {
				return env.Config.GetInt(generationconfig.ImageParallel)
			},
			Search: tools.Rare,
			// The results draw a card of the picture made, so they are never cut
			Preview: tools.Preview{Whole: true},
		},
		{
			Name: Upscale, Toolset: "image_gen", Title: "Upscale", About: "Make an image larger and sharper", Group: images,
			Icon: tools.IconWrite, Subject: "image_url",
			Schema:    upscaleSchema(nil),
			Dynamic:   r.upscaleSchema,
			Handler:   r.upscale,
			Check:     r.upscaleOffered,
			Lacks:     func(*tools.Env) string { return "It needs an image service that is set up and upscales pictures." },
			Unfocused: true,
			Timeout:   upscaleTimeout,
			Search:    tools.Rare,
			// The results draw a card of the picture made larger, so they are never cut
			Preview: tools.Preview{Whole: true},
		},
		{
			Name: Video, Toolset: "video_gen", Title: "Video", About: "Make a video from a description or an image", Group: videos,
			Icon: tools.IconWrite, Subject: "prompt",
			Schema:    videoSchema(),
			Dynamic:   r.videoSchema,
			Handler:   r.video,
			Check:     r.videoOffered,
			Lacks:     func(*tools.Env) string { return "It needs a video service that is set up." },
			Unfocused: true,
			Timeout:   videoTimeout,
			// The results draw a card of the video made, so they are never cut
			Preview: tools.Preview{Whole: true},
		},
	}
}

// Whether the service that makes the kind with the settings is set up
func (r *registrant) ready(cfg *config.Config, kind generation.Kind) bool {
	service, err := r.services.Active(cfg, kind)
	return err == nil && service.Set(cfg)
}

// Whether video_generate is offered: Videos on, the one control of it, and the service that makes them set up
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

// Job of a call: its settings, the tokens it takes counted against the session under the image generation task, the files of this
// machine it reads guarded as the file tools guard them, and how far a long job got told to whoever watches the call
func (r *registrant) job(call *tools.Call) *generation.Job {
	cfg := call.Env.Config
	j := &generation.Job{Config: cfg, Guard: func(path string) string { return r.guard.Unreadable(cfg, path) }, Progress: call.Progress}
	if aux := call.Env.Aux; aux != nil && aux.Used != nil {
		j.Used = func(route provider.Route, usage provider.Usage) { aux.Used(task, route, usage) }
	}
	return j
}

// Text of an argument, other values written out. Empty when absent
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

// Texts of an argument that is one text or a list of them, blanks left out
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

// True or false of an argument that is one, or a word that says one. nil otherwise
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

// Envelope of a failure before any service was asked
func failure(kind generation.Kind, text, errorType, service string) string {
	return tools.JSON(generation.Call{Provider: service}.Fail(text, errorType).Envelope(kind))
}

// Draws or edits a picture with the service in use: its sources read where the agent saw them, its result kept in the cache, shown in the
// window and handed to the model with the path the agent's commands see it at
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
	service, err := r.services.Active(cfg, generation.Image)
	if err != nil {
		kind := "no_provider_configured"
		var unregistered *generation.Unregistered
		if errors.As(err, &unregistered) {
			kind = "provider_not_registered"
		}
		return failure(generation.Image, err.Error(), kind, generation.Chosen(cfg, generation.Image))
	}
	request.Model = service.Model(cfg, generation.Image)
	takes := service.Images.Takes(cfg)
	for _, name := range generation.Controls {
		if value, ok := args[name]; ok && slices.Contains(takes.Controls, name) {
			if request.Controls == nil {
				request.Controls = map[string]any{}
			}
			request.Controls[name] = value
		}
	}
	// The service's own arguments go only as it declares them, each checked against its schema before it is asked
	given := map[string]any{}
	for name := range takes.Properties() {
		if value, ok := args[name]; ok {
			given[name] = value
		}
	}
	if request.Arguments, err = takes.Checked(service.Title, given); err != nil {
		return failure(generation.Image, err.Error(), "invalid_request", service.Name)
	}
	started := time.Now()
	result := service.Images.Generate(ctx, r.job(call), request)
	if result.Provider == "" {
		result.Provider = service.Name
	}
	envelope := result.Envelope(generation.Image)
	if result.OK {
		kept := cmp.Or(result.Copy, result.Media)
		r.shown(call, envelope, "image", kept)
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

// Whether image_upscale is offered: the image service in use is set up and upscales pictures
func (r *registrant) upscaleOffered(env *tools.Env) bool {
	service, err := r.services.Active(env.Config, generation.Image)
	return err == nil && service.Set(env.Config) && service.Images.Upscale != nil && len(service.Images.Takes(env.Config).Factors) > 0
}

func (r *registrant) upscaleSchema(env *tools.Env) map[string]any {
	service, err := r.services.Active(env.Config, generation.Image)
	if err != nil || service.Images.Upscale == nil {
		return nil
	}
	return upscaleSchema(service.Images.Takes(env.Config).Factors)
}

// Enlarges a picture with the image service in use: its source read where the agent saw it, the factor one the service takes, its progress
// told to whoever watches, the picture kept in the cache, shown in the window and handed to the model with the path the agent's commands see
// it at
func (r *registrant) upscale(ctx context.Context, call *tools.Call) string {
	cfg, args := call.Env.Config, call.Args
	source := strings.TrimSpace(text(args, "image_url"))
	if source == "" {
		return tools.ErrorResult(errors.New("image_url is required: the picture to upscale"))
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
		kind := "no_provider_configured"
		var unregistered *generation.Unregistered
		if errors.As(err, &unregistered) {
			kind = "provider_not_registered"
		}
		return failure(generation.Image, err.Error(), kind, generation.Chosen(cfg, generation.Image))
	}
	if service.Images.Upscale == nil {
		return failure(generation.Image, service.Title+" does not upscale pictures. The user can pick an image service that upscales with /images.", "modality_unsupported",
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
		call.Display = tools.ThumbnailFile(kept)
		log.Info().Msgf("Upscaled image %dx via %s in %.1fs", factor, result.Provider, time.Since(started).Seconds())
	} else {
		log.Error().Msg("Error upscaling image: " + result.Error)
	}
	r.journal.Record(cfg, generationconfig.ImageDebug, Upscale, map[string]any{"provider": result.Provider, "model": result.Model, "success": result.OK,
		"error": strs.Nullable(result.Error), "generation_time": time.Since(started).Seconds(), "parameters": map[string]any{"factor": factor}})
	return tools.JSON(envelope)
}

// Adds where the file is on this machine and where the agent's commands see it, when they run in a sandbox that sees it elsewhere
func (r *registrant) shown(call *tools.Call, envelope map[string]any, field, media string) {
	if call.Env.Visible == nil || !filepath.IsAbs(media) {
		return
	}
	if visible := call.Env.Visible(media); visible != "" && visible != media {
		envelope["host_"+field], envelope["agent_visible_"+field] = media, visible
	}
}

// Makes a video with the service in use from text, a still or reference pictures
func (r *registrant) video(ctx context.Context, call *tools.Call) string {
	cfg, args := call.Env.Config, call.Args
	for _, name := range []string{"prompt", "image_url", "aspect_ratio", "resolution", "negative_prompt"} {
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
		var unregistered *generation.Unregistered
		if errors.As(err, &unregistered) {
			return failure(generation.Video, err.Error(), "provider_not_registered", unregistered.Name)
		}
		return failure(generation.Video, err.Error(), "no_provider_configured", "")
	}
	request.Model = service.Model(cfg, generation.Video)
	result := service.Videos.Generate(ctx, r.job(call), request)
	if result.Provider == "" {
		result.Provider = service.Name
	}
	envelope := result.Envelope(generation.Video)
	if result.OK {
		r.shown(call, envelope, "video", result.Media)
	} else {
		log.Warn().Msgf("video_gen provider '%s' failed: %s", service.Name, result.Error)
	}
	return tools.JSON(envelope)
}

// The groups of the tools that make images and videos, whose options are the areas of images and of videos
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: images, Area: generationconfig.ImageKey, Order: 90}, {Title: videos, Area: generationconfig.VideoKey, Order: 95}}
}
