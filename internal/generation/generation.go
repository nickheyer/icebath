package generation

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// What a service makes
type Kind string

const (
	Image Kind = "image"
	Video Kind = "video"
)

// Tool that makes videos, whose view the app shows every tool that hands back the envelope of a video with
const VideoTool = "video_generate"

// Setting that chooses the service of the kind
func (k Kind) choice() string {
	if k == Video {
		return generationconfig.VideoProvider
	}
	return generationconfig.ImageProvider
}

// A service that draws pictures, makes videos or both, what a generation plugin registers
type Service struct {
	// As image_gen.provider and video_gen.provider name it
	Name    string
	Aliases []string
	Title   string
	// Whether it can be used with the settings, its key or sign-in there
	Ready func(cfg *config.Config) bool
	// How a user sets it up
	Setup  Setup
	Images *Images
	Videos *Videos
}

// What a user sets up to use a service
type Setup struct {
	// Price in a word, free for one that costs nothing
	Badge string
	// Setting of the API key of its own it asks for, empty when it asks for none
	Key string
	// What the key is called and where to get one
	Prompt, Link string
	// Kinds of model provider whose account it uses instead, the first the one a user adds. None for a service with a key of its own
	Providers []string
	// Variables of the profile it needs set besides, such as those the manifest of an extension names. None for a service that needs no
	// more
	Needs []string
}

// Pictures of a service
type Images struct {
	// What it draws and how, a line for the picker
	About string
	// Section of its settings for pictures, whose page is its page under Images
	Section string
	// Setting of its own that names the model it draws with, empty for its default: the one model of the service
	Model string
	// Models it draws with, as the picker lists them, and the one it uses when no setting names one
	Models  func(ctx context.Context, cfg *config.Config) []Model
	Default func(ctx context.Context, cfg *config.Config) string
	// What the model it would draw with takes, which shapes the arguments of image_generate
	Takes    func(cfg *config.Config) ImageTakes
	Generate func(ctx context.Context, job *Job, request ImageRequest) Result
	// Enlarges a picture it is handed by one of the factors its Takes names, which image_upscale offers. nil for a service that upscales
	// nothing
	Upscale func(ctx context.Context, job *Job, request UpscaleRequest) Result
}

// Videos of a service
type Videos struct {
	About string
	// Section of its settings for videos, whose page is its page under Videos
	Section string
	// Setting of its own that names the model it makes videos with, empty for its default: the one model of the service
	Model   string
	Models  func(ctx context.Context, cfg *config.Config) []Model
	Default func(ctx context.Context, cfg *config.Config) string
	// What the model it would make videos with takes, which shapes the arguments of video_generate
	Takes    func(cfg *config.Config) VideoTakes
	Generate func(ctx context.Context, job *Job, request VideoRequest) Result
}

// Model is one model of a service with the facts the service states about it, as its listing, its published request schema and its
// refusals give them, and as the pickers list it. A field is empty while no source states it.
type Model struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	// Speed is how long the model took on this profile, measured from its own past jobs
	Speed string `json:"speed,omitempty"`
	// Strengths is the service's own description of the model
	Strengths string `json:"strengths,omitempty"`
	// Price is the service's stated price, written for a person
	Price string `json:"price,omitempty"`
	// What it makes videos from, text and image. Its lengths in seconds, zero when not known
	Modalities  []string `json:"modalities,omitempty"`
	MinDuration int      `json:"min_duration,omitempty"`
	MaxDuration int      `json:"max_duration,omitempty"`
	// Kind is what it makes, image or video, as the service states it
	Kind Kind `json:"kind,omitempty"`
	// Inputs lists what the service states it takes besides text, such as image, video or audio
	Inputs []string `json:"inputs,omitempty"`
	// Edit is the id the service lists for editing pictures with this model, when that is another id
	Edit string `json:"edit,omitempty"`
	// Image is the id the service lists for making videos from a still with this model, when that is another id
	Image string `json:"image,omitempty"`
	// Aspects, Resolutions, Sizes, Durations and Qualities are the values the service lists for those request fields
	Aspects     []string `json:"aspects,omitempty"`
	Resolutions []string `json:"resolutions,omitempty"`
	Sizes       []string `json:"sizes,omitempty"`
	Durations   []int    `json:"durations,omitempty"`
	Qualities   []string `json:"qualities,omitempty"`
	// References is the most pictures it takes in one request, 0 when not stated
	References int `json:"references,omitempty"`
	// Prompt is the longest prompt it takes, in characters, 0 when not stated
	Prompt int `json:"prompt,omitempty"`
	// Schema is the JSON schema of the request input the service publishes for the model, nil when it publishes none
	Schema map[string]any `json:"schema,omitempty"`
	// Refused maps a request field the service refused for the model to the value or the field to send in its place, empty to leave it out
	Refused map[string]string `json:"refused,omitempty"`
	// Took holds how many seconds the model's last jobs on this profile took, newest last
	Took       []float64 `json:"took,omitempty"`
	Default    bool      `json:"default,omitempty"`
	Deprecated bool      `json:"deprecated,omitempty"`
	// Extra holds listing fields only the service's own code reads
	Extra map[string]any `json:"extra,omitempty"`
}

// Uncapped is the picture count that ImageTakes and VideoTakes give for a model that takes a list of pictures while no listing, schema
// or refusal has stated how many.
const Uncapped = math.MaxInt32

// What the picture model of a service takes
type ImageTakes struct {
	// Edits or restyles the pictures it is handed, besides drawing from text
	Edits bool
	// Most pictures it takes in all, the main one and its references, Uncapped when no source states the limit
	References int
	// Takes the high resolution pass of image_generate's upscale
	Upscale bool
	// Creative controls it takes, of Controls
	Controls []string
	// The pictures it is handed give the look only, they are not edited
	Style bool
	// What the pickers say of the service as the settings have it, such as what its storage keeps
	Notes []string
	// Arguments of its own beyond those every service shares, such as steps, guidance or a style of its own: a JSON schema of an object
	// whose properties image_generate offers the model, a call checked against it before the service is asked. nil for none
	Arguments map[string]any
	// Values of its own arguments a person set on its page, which a call's own replace
	Defaults map[string]any
	// Factors its upscale enlarges a picture by, the first the one taken when a call names none
	Factors []int
}

// One image_upscale call as a service is asked it
type UpscaleRequest struct {
	// Picture to enlarge: a URL, a data URL or a path of this machine
	Image string
	// Times it is enlarged, one of the factors the service takes
	Factor int
	// What the picture shows, which some upscalers sharpen by. Empty for none
	Prompt string
	// Model the service's own setting names, empty for its default
	Model string
}

// Creative controls a picture model may take, in the order image_generate lists them
var Controls = []string{"creativity", "thinking", "resolution", "intensity", "complexity", "movement"}

// What the video model of a service takes
type VideoTakes struct {
	// What it makes videos from: text, image
	Modalities  []string
	Aspects     []string
	Resolutions []string
	MinDuration int
	MaxDuration int
	// Takes the audio toggle, makes audio with every video whatever is asked, takes a negative prompt, a seed, the upscale pass
	Audio, AudioAlways, Negative, Seed, Upscale bool
	// Most reference pictures it takes
	References int
	// Lines the description of video_generate and the pickers add for it, such as how its videos chain into its own edit tools
	Notes []string
}

// One image_generate call as a service is asked it
type ImageRequest struct {
	Prompt string
	// landscape, square or portrait
	Aspect string
	// Picture to edit or restyle and the references after it: URLs, data URLs or paths of this machine
	Image      string
	References []string
	// High resolution pass asked for, nil for default
	Upscale *bool
	// Creative controls the call gave that the service takes, by name
	Controls map[string]any
	// Arguments of the service's own, the call's over the user's, checked against its schema
	Arguments map[string]any
	// Model the service's own setting names, empty for its default
	Model string
}

// Pictures a call hands a service, the main one first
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

// One video_generate call as a service is asked it
type VideoRequest struct {
	Prompt string
	// Model the service's own setting names, empty for its default
	Model string
	// Still to animate, and reference pictures: URLs, data URLs or paths of this machine
	Image      string
	References []string
	// Seconds asked for, nil for default
	Duration *int
	// Aspect ratio and resolution asked for, 16:9 and 720p when the call named none
	Aspect     string
	Resolution string
	Negative   string
	Audio      *bool
	Seed       *int
	Upscale    *bool
}

// What a service is handed to make one picture or video
type Job struct {
	Config *config.Config
	// Told of the tokens a call billed by them took and the route it went to. nil when nobody counts them
	Used func(route provider.Route, usage provider.Usage)
	// Why a file of this machine the job is asked to read may not be read, as the tools guard the reads of the profile. nil where nothing
	// guards them
	Guard func(path string) string
	// Told how far a job that takes a while got: done out of total, total nil when not known, and what it does now. nil where nobody
	// watches
	Progress func(done float64, total *float64, message string)
}

// Records the tokens a call took when it reported any
func (j *Job) Record(route provider.Route, report any) {
	if j.Used == nil {
		return
	}
	if usage, ok := Usage(report); ok {
		j.Used(route, usage)
	}
}

// Tells whoever watches the job how far it got, a percent from 0 to 100 or below 0 when not known, and what it does now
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
	// Services of the profile of the settings, such as those the extensions it installed bring besides the ones every profile has
	Services(cfg *config.Config) []Service
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Generation
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every service of the profile of the settings, in the order they were registered, one whose name an earlier service has left out so an
// extension never shadows a built in one. A service of a kind without the section of its page or the setting of its model is a mistake of
// the code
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

// Services of the profile that make the kind
func (r *Registry) Making(cfg *config.Config, kind Kind) []Service {
	return slices.DeleteFunc(r.Services(cfg), func(s Service) bool { return !s.Makes(kind) })
}

// Service of the profile with the name that makes the kind
func (r *Registry) Service(cfg *config.Config, kind Kind, name string) (Service, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, service := range r.Making(cfg, kind) {
		if service.Matches(name) {
			return service, true
		}
	}
	return Service{}, false
}

// Matches reports whether the service is named by name (or one of its aliases).
func (s Service) Matches(name string) bool {
	return s.Name == name || slices.Contains(s.Aliases, name)
}

// Host the registry is nested in, through which plugins reach every service
func (r *Registry) Host() *Generation {
	return r.host
}

// Whether the service makes the kind
func (s Service) Makes(kind Kind) bool {
	if kind == Video {
		return s.Videos != nil
	}
	return s.Images != nil
}

// What it makes of the kind and how, a line for the pickers
func (s Service) About(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.About
	case kind == Image && s.Images != nil:
		return s.Images.About
	}
	return ""
}

// Setting of its own that names its model for the kind, empty for a kind it does not make
func (s Service) ModelSetting(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.Model
	case kind == Image && s.Images != nil:
		return s.Images.Model
	}
	return ""
}

// Model its own setting names for the kind, empty for its default
func (s Service) Model(cfg *config.Config, kind Kind) string {
	if key := s.ModelSetting(kind); key != "" {
		return strings.TrimSpace(cfg.GetString(key))
	}
	return ""
}

// Section of its settings for the kind, whose page is its page
func (s Service) Section(kind Kind) string {
	switch {
	case kind == Video && s.Videos != nil:
		return s.Videos.Section
	case kind == Image && s.Images != nil:
		return s.Images.Section
	}
	return ""
}

// Whether it can be used with the settings
func (s Service) Set(cfg *config.Config) bool {
	return s.Ready != nil && s.Ready(cfg)
}

// Service chosen for the kind, lower cased, empty on Automatic
func Chosen(cfg *config.Config, kind Kind) string {
	if chosen := strings.ToLower(strings.TrimSpace(cfg.GetString(kind.choice()))); chosen != generationconfig.Auto {
		return chosen
	}
	return ""
}

// Service that makes the kind with the settings: the one chosen, set up or not, otherwise the first set up. An error the model reads when
// the one chosen is not registered or none is set up
func (r *Registry) Active(cfg *config.Config, kind Kind) (Service, error) {
	making, chosen := r.Making(cfg, kind), Chosen(cfg, kind)
	if i := pick(making, chosen, func(at int) bool { return making[at].Set(cfg) }); i >= 0 {
		return making[i], nil
	}
	if chosen != "" {
		return Service{}, &Unregistered{Kind: kind, Name: chosen}
	}
	if kind == Video {
		return Service{}, fmt.Errorf("No video generation backend is configured. The user picks a backend with /videos (%s).", names(making))
	}
	return Service{}, fmt.Errorf("Image generation is unavailable: no image service is set up. The user picks a service with /images (%s).",
		names(making))
}

// Service chosen in the settings that no plugin registers
type Unregistered struct {
	Kind Kind
	Name string
}

func (e *Unregistered) Error() string {
	if e.Kind == Video {
		return fmt.Sprintf("video_gen.provider='%s' is set but no plugin registered that name. The user picks an installed video service with /videos.", e.Name)
	}
	return fmt.Sprintf("image_gen.provider='%s' is set but no plugin registered that name. The user picks an installed image service with /images.", e.Name)
}

// Names of the services as a list for a sentence
func names(services []Service) string {
	var titles []string
	for _, service := range services {
		titles = append(titles, service.Title)
	}
	if len(titles) == 0 {
		return "none is installed"
	}
	return strings.Join(titles, ", ")
}

// Image and video services of the plugins, and the cache what they make is kept in
type Generation struct {
	Registry
}

// The choices of service the settings offer list those of the profile whose settings are read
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
	generationconfig.Register(cfg, options(Image, "The first service that is ready"), options(Video, "The first service that is ready"))
	g.guard(cfg)
	return g
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (g *Generation) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = g
	}
	g.Registry.Register(registrant)
}
