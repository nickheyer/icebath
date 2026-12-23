package generation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Kind identifies the type of media a service generates.
type Kind string

const (
	Image Kind = "image"
	Video Kind = "video"
)

// VideoTool is the tool name associated with the video generation result view.
const VideoTool = "video_generate"

// choice returns the config key selecting the provider for kind.
func (k Kind) choice() string {
	if k == Video {
		return generationconfig.VideoProvider
	}
	return generationconfig.ImageProvider
}

// Service defines an image or video generation provider registered by a plugin.
type Service struct {
	// Name is the provider identifier used in image_gen.provider and video_gen.provider.
	Name    string
	Aliases []string
	Title   string
	// Ready reports whether the service is configured and usable.
	Ready func(cfg *config.Config) bool
	// Setup describes the credentials or environment variables required to use the service.
	Setup  Setup
	Images *Images
	Videos *Videos
}

// Setup describes how a user configures a generation service.
type Setup struct {
	// Badge is an optional label such as "free".
	Badge string
	// Key is the config key for the service's own API key, if any.
	Key string
	// Prompt and Link describe how to obtain the API key.
	Prompt, Link string
	// Providers lists model provider keys with accounts reused by this service.
	Providers []string
	// Needs lists additional profile variables required by the service.
	Needs []string
}

// Images configures image generation and optional upscaling for a Service.
type Images struct {
	// About is a short description for the provider picker.
	About string
	// Section is the config section key for this service's image settings.
	Section string
	// Model is the config key for selecting the image model.
	Model string
	// Models returns available models, and Default returns the fallback model ID.
	Models  func(ctx context.Context, cfg *config.Config) []Model
	Default func(ctx context.Context, cfg *config.Config) string
	// Takes returns the capabilities and custom argument schema for the active image model.
	Takes    func(cfg *config.Config) ImageTakes
	Generate func(ctx context.Context, job *Job, request ImageRequest) Result
	// Upscale enlarges an image by one of the factors declared in Takes, or nil if unsupported.
	Upscale func(ctx context.Context, job *Job, request UpscaleRequest) Result
}

// Videos configures video generation for a Service.
type Videos struct {
	About string
	// Section is the config section key for this service's video settings.
	Section string
	// Model is the config key for selecting the video model.
	Model   string
	Models  func(ctx context.Context, cfg *config.Config) []Model
	Default func(ctx context.Context, cfg *config.Config) string
	// Takes returns the capabilities for the active video model.
	Takes    func(cfg *config.Config) VideoTakes
	Generate func(ctx context.Context, job *Job, request VideoRequest) Result
}

// Model describes a generation model's capabilities, pricing, and learned constraints.
type Model struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Speed is the median job duration observed on this profile.
	Speed string `json:"speed,omitempty"`
	// Strengths is the provider's description of the model.
	Strengths string `json:"strengths,omitempty"`
	// Price is a human-readable pricing string.
	Price string `json:"price,omitempty"`
	// Modalities and duration bounds (in seconds) supported for video generation.
	Modalities  []string `json:"modalities,omitempty"`
	MinDuration int      `json:"min_duration,omitempty"`
	MaxDuration int      `json:"max_duration,omitempty"`
	// Kind indicates whether the model generates images or videos.
	Kind Kind `json:"kind,omitempty"`
	// Inputs lists non-text input types supported (e.g., image, video, audio).
	Inputs []string `json:"inputs,omitempty"`
	// Edit is an alternate model ID used for image editing.
	Edit string `json:"edit,omitempty"`
	// Image is an alternate model ID used for image-to-video generation.
	Image string `json:"image,omitempty"`
	// Aspects, Resolutions, Sizes, Durations, and Qualities list supported field values.
	Aspects     []string `json:"aspects,omitempty"`
	Resolutions []string `json:"resolutions,omitempty"`
	Sizes       []string `json:"sizes,omitempty"`
	Durations   []int    `json:"durations,omitempty"`
	Qualities   []string `json:"qualities,omitempty"`
	// References is the maximum number of input images accepted per request (0 if unspecified).
	References int `json:"references,omitempty"`
	// Prompt is the maximum prompt length in characters (0 if unspecified).
	Prompt int `json:"prompt,omitempty"`
	// Schema is the JSON schema for model inputs, if published.
	Schema map[string]any `json:"schema,omitempty"`
	// Refused maps rejected request fields to replacement values/fields (empty to omit).
	Refused map[string]string `json:"refused,omitempty"`
	// Took stores recent job durations in seconds, newest last.
	Took       []float64 `json:"took,omitempty"`
	Default    bool      `json:"default,omitempty"`
	Deprecated bool      `json:"deprecated,omitempty"`
	// Extra contains provider-specific listing metadata.
	Extra map[string]any `json:"extra,omitempty"`
}

// Uncapped indicates no known limit on the number of input images.
const Uncapped = math.MaxInt32

// ImageTakes describes the capabilities and custom arguments of the active image model.
type ImageTakes struct {
	// Edits reports whether the model can edit or restyle input images.
	Edits bool
	// References is the maximum total input images (main plus references), or Uncapped.
	References int
	// Upscale reports whether the model supports image_generate's upscale option.
	Upscale bool
	// Controls lists supported creative controls from Controls.
	Controls []string
	// Style reports whether input images act solely as style references rather than edits.
	Style bool
	// Notes lists informational lines shown in the picker.
	Notes []string
	// Arguments is a JSON schema for provider-specific arguments validated before calling the service.
	Arguments map[string]any
	// Defaults specifies default values for custom arguments.
	Defaults map[string]any
	// Factors lists supported upscale factors for image_upscale.
	Factors []int
}

// UpscaleRequest specifies parameters for an image_upscale call.
type UpscaleRequest struct {
	// Image is the source image URL, data URL, or local path.
	Image string
	// Factor is the requested upscale multiplier.
	Factor int
	// Prompt optionally describes the image for guided upscalers.
	Prompt string
	// Model overrides the service's default model.
	Model string
}

// Controls lists creative control parameters supported by image_generate.
var Controls = []string{"creativity", "thinking", "resolution", "intensity", "complexity", "movement"}

// VideoTakes describes the capabilities of the active video model.
type VideoTakes struct {
	// Modalities lists supported input types (e.g., text, image).
	Modalities  []string
	Aspects     []string
	Resolutions []string
	MinDuration int
	MaxDuration int
	// Supported capability flags for audio, negative prompts, seeds, and upscaling.
	Audio, AudioAlways, Negative, Seed, Upscale bool
	// References is the maximum number of reference images.
	References int
	// Notes lists additional capability lines for video_generate and pickers.
	Notes []string
}

// ImageRequest specifies parameters for an image_generate call.
type ImageRequest struct {
	Prompt string
	// Aspect is one of landscape, square, or portrait.
	Aspect string
	// Image is the primary input image and References are additional input images (URLs, data URLs, or local paths).
	Image      string
	References []string
	// Upscale requests a high-resolution pass when non-nil.
	Upscale *bool
	// Controls contains supported creative control values by name.
	Controls map[string]any
	// Arguments contains validated custom arguments merged with defaults.
	Arguments map[string]any
	// Model overrides the service's default model.
	Model string
}

// Sources returns trimmed, non-empty input image sources up to limit (all if limit < 0).
func (r ImageRequest) Sources(limit int) []string {
	var sources []string
	if image := strings.TrimSpace(r.Image); image != "" {
		sources = append(sources, image)
	}
	for _, ref := range r.References {
		if ref = strings.TrimSpace(ref); ref != "" {
			sources = append(sources, ref)
		}
	}
	if limit >= 0 && len(sources) > limit {
		sources = sources[:limit]
	}
	return sources
}

// VideoRequest specifies parameters for a video_generate call.
type VideoRequest struct {
	Prompt string
	// Model overrides the service's default model.
	Model string
	// Image is the initial frame and References are additional reference images (URLs, data URLs, or local paths).
	Image      string
	References []string
	// Duration is the requested length in seconds when non-nil.
	Duration *int
	// Aspect and Resolution default to 16:9 and 720p when empty.
	Aspect     string
	Resolution string
	Negative   string
	Audio      *bool
	Seed       *int
	Upscale    *bool
}

// Job provides runtime context and callbacks for a generation call.
type Job struct {
	Config *config.Config
	// Used records token usage for a route when non-nil.
	Used func(route provider.Route, usage provider.Usage)
	// Guard returns an error reason if a local file path may not be read.
	Guard func(path string) string
	// Progress reports completion progress (done out of total, or indeterminate when total is nil).
	Progress func(done float64, total *float64, message string)
}

// Record reports token usage from report if Job.Used is set.
func (j *Job) Record(route provider.Route, report any) {
	if j.Used == nil {
		return
	}
	if usage, ok := Usage(report); ok {
		j.Used(route, usage)
	}
}

// Report invokes Job.Progress with a percentage (0-100, or < 0 for indeterminate) and status message.
func (j *Job) Report(percent float64, message string) {
	if j == nil || j.Progress == nil {
		return
	}
	if percent < 0 {
		j.Progress(0, nil, message)
		return
	}
	total := 100.0
	j.Progress(min(percent, total), &total, message)
}

type Registrant interface {
	// Services returns the generation services available for cfg.
	Services(cfg *config.Config) []Service
}

type Registry struct {
	registrants []Registrant
	// host is the parent Generation instance, or nil.
	host *Generation
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Services returns all registered services for cfg, deduplicated by Name so extensions do not shadow built-in services.
func (r *Registry) Services(cfg *config.Config) []Service {
	var services []Service
	taken := map[string]bool{}
	for _, registrant := range r.registrants {
		for _, service := range registrant.Services(cfg) {
			if (service.Images != nil && (service.Images.Section == "" || service.Images.Model == "")) ||
				(service.Videos != nil && (service.Videos.Section == "" || service.Videos.Model == "")) {
				panic("generation: service " + service.Name + " is missing its settings section or model setting")
			}
			if !taken[service.Name] {
				taken[service.Name] = true
				services = append(services, service)
			}
		}
	}
	return services
}

// Making returns all services that support kind.
func (r *Registry) Making(cfg *config.Config, kind Kind) []Service {
	return slices.DeleteFunc(r.Services(cfg), func(s Service) bool { return !s.Makes(kind) })
}

// Service looks up a service by name or alias that supports kind.
func (r *Registry) Service(cfg *config.Config, kind Kind, name string) (Service, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, service := range r.Making(cfg, kind) {
		if service.Matches(name) {
			return service, true
		}
	}
	return Service{}, false
}

// Matches reports whether name matches the service's Name or one of its Aliases.
func (s Service) Matches(name string) bool {
	return s.Name == name || slices.Contains(s.Aliases, name)
}

// Host returns the parent Generation instance.
func (r *Registry) Host() *Generation {
	return r.host
}

// Makes reports whether the service supports kind.
func (s Service) Makes(kind Kind) bool {
	if kind == Video {
		return s.Videos != nil
	}
	return s.Images != nil
}

// About returns the service description for kind.
func (s Service) About(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.About
	case kind == Image && s.Images != nil:
		return s.Images.About
	}
	return ""
}

// ModelSetting returns the config key for the service's model setting for kind.
func (s Service) ModelSetting(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.Model
	case kind == Image && s.Images != nil:
		return s.Images.Model
	}
	return ""
}

// Model returns the configured model ID for kind, or an empty string for the default.
func (s Service) Model(cfg *config.Config, kind Kind) string {
	if key := s.ModelSetting(kind); key != "" {
		return strings.TrimSpace(cfg.GetString(key))
	}
	return ""
}

// ResolveModel picks the model for a single request: requested takes precedence, then a non-empty string in given["model"],
// then the service's configured model. When an explicit override differs from the configured model and the service publishes
// a model list, an unlisted ID is refused with a *Refusal naming the configured model.
func (s Service) ResolveModel(ctx context.Context, cfg *config.Config, kind Kind, requested string, given map[string]any) (string, error) {
	chosen := strings.TrimSpace(requested)
	if chosen == "" && given != nil {
		if m, ok := given["model"].(string); ok {
			chosen = strings.TrimSpace(m)
		}
	}
	configured := s.Model(cfg, kind)
	if chosen == "" {
		return configured, nil
	}
	if configured != "" && chosen == configured {
		return configured, nil
	}
	var list func(context.Context, *config.Config) []Model
	var fallback func(context.Context, *config.Config) string
	switch kind {
	case Video:
		if s.Videos != nil {
			list, fallback = s.Videos.Models, s.Videos.Default
		}
	default:
		if s.Images != nil {
			list, fallback = s.Images.Models, s.Images.Default
		}
	}
	if list == nil {
		return chosen, nil
	}
	models := list(ctx, cfg)
	if len(models) == 0 {
		return chosen, nil
	}
	if matched, ok := FindModel(models, chosen); ok {
		return matched.ID, nil
	}
	active := configured
	if active == "" && fallback != nil {
		active = strings.TrimSpace(fallback(ctx, cfg))
	}
	if active == "" {
		if model, ok := FirstModel(models, nil); ok {
			active = model.ID
		}
	}
	if active != "" {
		return "", &Refusal{Text: fmt.Sprintf("%s does not list model %q. Omit model to use the configured model (%s).", s.Title, chosen, active)}
	}
	return "", &Refusal{Text: fmt.Sprintf("%s does not list model %q. Omit model to use the configured model.", s.Title, chosen)}
}

// Section returns the config section key for kind.
func (s Service) Section(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.Section
	case kind == Image && s.Images != nil:
		return s.Images.Section
	}
	return ""
}

// Set reports whether the service is ready for use.
func (s Service) Set(cfg *config.Config) bool {
	return s.Ready != nil && s.Ready(cfg)
}

// Chosen returns the configured provider name for kind, or an empty string if set to Auto.
func Chosen(cfg *config.Config, kind Kind) string {
	if chosen := strings.ToLower(strings.TrimSpace(cfg.GetString(kind.choice()))); chosen != generationconfig.Auto {
		return chosen
	}
	return ""
}

// Active returns the selected or first ready service for kind, or an error if unavailable.
func (r *Registry) Active(cfg *config.Config, kind Kind) (Service, error) {
	if kind == Video && !On(cfg, kind) {
		return Service{}, errors.New("Video generation is disabled. Enable it with /videos.")
	}
	making, chosen := r.Making(cfg, kind), Chosen(cfg, kind)
	if i := pick(making, chosen, func(at int) bool { return making[at].Set(cfg) }); i >= 0 {
		if !making[i].Set(cfg) {
			msg := r.Standing(cfg, kind).Hindrance()
			if msg == "" {
				msg = making[i].Title + " is not configured."
			}
			return Service{}, &Unconfigured{Kind: kind, Service: making[i], Message: msg}
		}
		return making[i], nil
	}
	if chosen != "" {
		return Service{}, &Unregistered{Kind: kind, Name: chosen}
	}
	if kind == Video {
		return Service{}, fmt.Errorf("Video generation is unavailable: no video service is configured. Select a service with /videos (%s).", names(making))
	}
	return Service{}, fmt.Errorf("Image generation is unavailable: no image service is configured. Select a service with /images (%s).",
		names(making))
}

// ActiveErrorType maps an Active error to its error_type string.
func ActiveErrorType(err error) string {
	if _, ok := errors.AsType[*Unregistered](err); ok {
		return "provider_not_registered"
	}
	if _, ok := errors.AsType[*Unconfigured](err); ok {
		return "provider_not_configured"
	}
	return "no_provider_configured"
}

// Unconfigured indicates the selected service is registered without required credentials or settings.
type Unconfigured struct {
	Kind    Kind
	Service Service
	Message string
}

func (e *Unconfigured) Error() string { return e.Message }

// Unregistered indicates the configured provider name is not registered by any plugin.
type Unregistered struct {
	Kind Kind
	Name string
}

func (e *Unregistered) Error() string {
	if e.Kind == Video {
		return fmt.Sprintf("video_gen.provider=%q is set, but no plugin provides it. Pick an installed video service with /videos.", e.Name)
	}
	return fmt.Sprintf("image_gen.provider=%q is set, but no plugin provides it. Pick an installed image service with /images.", e.Name)
}

// names joins service titles into a comma-separated list.
func names(services []Service) string {
	var titles []string
	for _, service := range services {
		titles = append(titles, service.Title)
	}
	if len(titles) == 0 {
		return "none installed"
	}
	return strings.Join(titles, ", ")
}

// Generation manages image and video generation services.
type Generation struct {
	Registry
}

// New creates a Generation registry, registers its config settings, and attaches write guards.
func New(cfg *config.Config) *Generation {
	g := &Generation{}
	g.Registry.host = g
	options := func(kind Kind, automatic string) func(values *config.Config) []config.Option {
		return func(values *config.Config) []config.Option {
			out := []config.Option{{Value: generationconfig.Auto, Title: "Automatic", About: automatic}}
			for _, service := range g.Making(values, kind) {
				out = append(out, config.Option{Value: service.Name, Title: service.Title, About: service.About(kind)})
			}
			return out
		}
	}
	generationconfig.Register(cfg, options(Image, "First ready service"), options(Video, "First ready service"))
	g.guard(cfg)
	return g
}

// Register adds a registrant, linking nested registries to this Generation host.
func (g *Generation) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}
