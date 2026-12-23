package speech

import (
	"context"
	"errors"
	"iter"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Voice describes a registered text-to-speech provider.
type Voice struct {
	// Provider ID used in tts.provider.
	Name  string
	Title string
	About string
	// Short display label used in logs (defaults to Title).
	Label string
	// Local indicates on-device synthesis.
	Local bool
	// Program indicates a user-configured CLI command.
	Program bool
	// Ready reports whether the voice can synthesize with current settings (must not install anything).
	Ready func(job *Job) bool
	// Limit returns the maximum character count per request (overridden by tts.<name>.max_text_length).
	Limit func(job *Job) int
	// Synthesize writes speech for request.Text to request.Path (or returns the actual path written).
	Synthesize func(ctx context.Context, job *Job, request Request) (string, error)
	// Stream provides live PCM synthesis, or nil for file-only voices.
	Stream *Stream
	// Opus specifies how the voice produces Ogg Opus audio for voice bubbles.
	Opus Opus
	// Format overrides the output extension when the voice only writes a fixed format (such as wav).
	Format string
	// Warm preloads resident model state when non-nil and reports whether it loaded, found it loaded, or signalled a program.
	Warm func(ctx context.Context, job *Job) (Warmth, error)
	// Release unloads resident model state when non-nil.
	Release func(ctx context.Context, job *Job) error
	// Resident keeps models loaded in memory between requests until all warm leases expire.
	Resident bool
	// Direct resolves the route a client may call itself with the profile's credentials, or nil when the voice only runs here.
	Direct func(ctx context.Context, job *Job) Route
	// Picker enables per-call voice selection and search by the model.
	Picker *Picker
	// Catalog provides dynamic voice lists for settings choices and model selection.
	Catalog *Catalog
	// Setup defines required keys, sign-in, packages, and system tools.
	Setup Setup
	// Choices lists the settings whose values SpeechService.Values lists, such as the voice or the model.
	Choices []Choices
}

// Choices defines selectable options for a service setting on the Voice page.
type Choices struct {
	Setting string
	// List returns available choices in display order, or an error explaining why they cannot be fetched.
	List func(ctx context.Context, job *Job) ([]Pick, error)
}

// Pick represents a single selectable option for a service setting.
type Pick struct {
	Value, Title, About string
}

// Fixed returns Choices backed by a static list of values.
func Fixed(setting string, values ...string) Choices {
	picks := make([]Pick, len(values))
	for i, value := range values {
		picks[i] = Pick{Value: value}
	}
	return Choices{Setting: setting, List: func(context.Context, *Job) ([]Pick, error) { return picks, nil }}
}

// Picker configures per-call voice selection and search for the model.
type Picker struct {
	// Sentence replaces the default user-configured voice line in the tool description.
	Sentence string
	// Description for the voice_id tool argument.
	About string
	// JSON Schema for the find_voices tool argument.
	Search map[string]any
	// Valid validates a per-call voice_id.
	Valid func(id string) error
	// Find queries available voices for find_voices and returns a model-readable result map.
	Find func(ctx context.Context, job *Job, query map[string]any) (map[string]any, error)
}

// Opus specifies how a voice produces Ogg Opus output for voice bubbles.
type Opus int

const (
	// NoOpus sends synthesized files as regular audio attachments.
	NoOpus Opus = iota
	// NativeOpus writes Ogg Opus directly when given an .ogg path.
	NativeOpus
	// TranscodedOpus converts output to Ogg Opus with ffmpeg on voice-bubble platforms.
	TranscodedOpus
	// OptedOpus always transcodes output to Ogg Opus (for example, voice_compatible user commands).
	OptedOpus
)

// Setup describes prerequisites required to use a speech service.
type Setup struct {
	// Environment variable names holding the API key (the first receives keys pasted in setup).
	Keys []string
	// Connected provider kind used in place of an API key.
	SignIn string
	// Python extra installed on request.
	Extra string
	// Required system binaries (such as espeak-ng).
	Programs []string
	// URL where users can obtain an API key.
	Link string
	// Pricing/recommendation badge shown in setup (for example, recommended · free, paid, free tier, free).
	Badge string
	// Human-readable requirement shown after "Needs " when none of the structured fields apply.
	Needs string
}

// Request configures a single speech synthesis call.
type Request struct {
	Text string
	// Output file path (extension determines format: .mp3 default, .ogg for voice bubbles, .wav for PCM).
	Path string
	// Speech rate multiplier (0.25 to 4), or 0 for default.
	Speed float64
	// Optional style/delivery instructions for voices that support voice design.
	Instructions string
	// Per-call voice override, or empty to use the configured voice.
	Voice string
}

// Stream provides real-time PCM synthesis for a single sentence.
type Stream struct {
	// Auto-selection priority when tts.streaming.provider is auto (lower wins).
	Rank int
	// Display label for logs (defaults to Title).
	Label string
	// Ready reports whether streaming is available with current profile settings.
	Ready func(job *Job) bool
	// Open starts synthesizing text as 16-bit little-endian mono PCM.
	Open func(ctx context.Context, job *Job, text string) (*PCM, error)
}

type PCM struct {
	Rate   int
	Chunks iter.Seq2[[]byte, error]
	// Stop releases streaming resources if the consumer stops early.
	Stop func()
}

// ConfigError indicates missing or invalid configuration or credentials.
type ConfigError struct{ Message string }

func (e *ConfigError) Error() string { return e.Message }

// Misconfigured constructs a *ConfigError with message.
func Misconfigured(message string) error { return &ConfigError{Message: message} }

// AbsentError indicates an uninstalled local engine with install instructions.
type AbsentError struct{ Message string }

func (e *AbsentError) Error() string { return e.Message }

func Absent(message string) error { return &AbsentError{Message: message} }

// DependencyError indicates a missing local runtime dependency such as a model file.
type DependencyError struct{ Message string }

func (e *DependencyError) Error() string { return e.Message }

// Raised maps a Python exception name and message into a ConfigError, DependencyError, or generic error.
func Raised(kind, message string) error {
	switch kind {
	case "ValueError", "UnicodeDecodeError", "UnicodeEncodeError", "UnicodeError", "JSONDecodeError", "Error":
		return Misconfigured(message)
	case "FileNotFoundError":
		return &DependencyError{Message: message}
	}
	return errors.New(message)
}

// IsConfig reports whether err is a *ConfigError.
func IsConfig(err error) bool {
	_, ok := errors.AsType[*ConfigError](err)
	return ok
}

// Number parses a config setting value as float64.
func Number(value any) float64 {
	return cast.ToFloat64(value)
}

// Speed resolves the playback speed from request, service setting own, or tts.speed.
func (j *Job) Speed(request Request, own string) (float64, bool) {
	if request.Speed > 0 {
		return request.Speed, true
	}
	key := own
	if key == "" {
		key = speedKey
	}
	if speed := j.Float(key); speed > 0 {
		return speed, true
	}
	return 1, false
}

// always is the default readiness check when Voice.Ready is nil.
func always(*Job) bool { return true }

// ready reports whether v can synthesize with job's settings.
func (v Voice) ready(job *Job) bool {
	if v.Ready == nil {
		return always(job)
	}
	return v.Ready(job)
}

// Key joins a config section and setting name.
func Key(section, name string) string {
	return section + "." + name
}

// Chosen returns the normalized service name selected at key.
func Chosen(cfg *config.Config, key string) string {
	return Normal(cfg.GetString(key))
}

// Ready reports whether voice v is ready with the job's profile settings.
func (j *Job) Ready(v Voice) bool {
	return v.ready(j)
}
