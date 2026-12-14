package speech

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// WakeRate is the required audio sample rate (16 kHz, mono, 16-bit) for wake-word engines.
const WakeRate = 16000

// Engine describes a registered wake-word detector that runs on the host with the microphone.
type Engine struct {
	// Provider ID used in wake_word.provider and accepted aliases.
	Name    string
	Aliases []string
	Title   string
	About   string
	// Priority when selecting an engine with a configured model file (lower wins).
	Rank int
	// Open indicates arbitrary-phrase support so this engine is preferred when no model file is set.
	Open bool
	// Python extra providing the native runtime, or empty for built-in engines.
	Extra string
	// Supported reports whether this engine is supported on the current host.
	Supported func(s *Speech) bool
	// Installed reports whether runtime dependencies are installed without triggering an install.
	Installed func(s *Speech, settings map[string]string) bool
	// Fetch downloads engine assets and reports progress steps via say.
	Fetch func(ctx context.Context, wake *Wake, say func(step string)) error
	// Setting key for the required model file, or empty if none is needed.
	Model string
	// KeyEnv is the profile environment variable holding the access key the engine needs, or empty when it needs none.
	KeyEnv string
	// KeyLink is where to get an access key, or empty.
	KeyLink string
	// New constructs a Hotword detector from the active wake configuration.
	New func(ctx context.Context, wake *Wake) (Hotword, error)
}

// Wake stores resolved wake-word settings and host state for a profile listener.
type Wake struct {
	Speech *Speech
	Phrase string
	// Detection sensitivity from 0 to 1 (higher triggers more readily).
	Sensitivity float64
	// Number of consecutive threshold-exceeding frames required to trigger (1 to 10).
	Frames int
	// Routing enables listening for wake phrases across all wake-enabled profiles.
	Routing bool
	// Active profile name and wake phrases for all enabled profiles.
	Profile  string
	Profiles []Phrase
	// Provider-specific settings keyed by config path (such as model files).
	Settings map[string]string
}

// Scratch returns the profile scratch directory (or system temp if unavailable) for transient listener files.
func (w *Wake) Scratch() string {
	return terminal.Scratch(w.Speech.config.ProfileDir(cmp.Or(w.Profile, w.Speech.config.Profile())))
}

// Getenv returns an environment variable from the target or active profile for listener downloads.
func (w *Wake) Getenv(name string) string {
	cfg, err := w.Speech.Profile(cmp.Or(w.Profile, w.Speech.config.Profile()))
	if err != nil {
		return ""
	}
	return cfg.Getenv(name)
}

// Phrase pairs a profile name with its wake phrase.
type Phrase struct {
	Profile string
	Phrase  string
}

// Setting returns the trimmed engine setting value for key.
func (w *Wake) Setting(key string) string {
	return strings.TrimSpace(w.Settings[key])
}

// Hotword detects wake words over 16 kHz audio frames.
type Hotword interface {
	FrameLength() int
	// Process feeds a frame and returns true when a wake word is detected.
	Process(frame []int16) (bool, error)
	// Reset clears buffered audio state so pre-pause audio cannot trigger.
	Reset() error
	Close()
}

// Matcher reports which phrase and profile triggered the most recent detection.
type Matcher interface {
	LastMatch() (phrase, profile string, ok bool)
}

// WakePhrase returns the effective wake phrase for cfg (custom phrase, "hey <profile>" with routing enabled, or DefaultPhrase).
func WakePhrase(cfg *config.Config) string {
	if own := strings.TrimSpace(cfg.GetString(speechconfig.WakePhrase)); own != "" {
		return own
	}
	if name := cfg.Profile(); cfg.GetBool(speechconfig.WakeProfileRouting) && name != "" && name != profile.Default {
		return "hey " + name
	}
	return speechconfig.DefaultPhrase
}

// WakeSettings extracts wake_word.* settings from cfg into the string map expected by Engine.Installed.
func WakeSettings(cfg *config.Config) map[string]string {
	settings := map[string]string{}
	if cfg == nil {
		return settings
	}
	for _, section := range cfg.Sections() {
		if section.Key != speechconfig.Wake && !strings.HasPrefix(section.Key, speechconfig.Wake+".") {
			continue
		}
		for _, setting := range section.Settings {
			key := setting.Key
			settings[key] = strings.TrimSpace(fmt.Sprint(cfg.Get(key)))
		}
	}
	return settings
}

// EngineStanding summarizes a wake-word engine's readiness on this computer for cfg.
type EngineStanding struct {
	Engine      Engine
	Ready       bool
	Supported   bool
	Installed   bool
	ModelNeeded bool
	Model       bool
	Keyed       bool
	Missing     string
}

func evaluateEngineStanding(sp *Speech, cfg *config.Config, settings map[string]string, e Engine) EngineStanding {
	supported := e.Supported == nil || e.Supported(sp)
	installed := supported
	if e.Installed != nil {
		installed = e.Installed(sp, settings)
	}
	modelNeeded := e.Model != ""
	modelVal := ""
	if modelNeeded {
		modelVal = strings.TrimSpace(settings[e.Model])
		if modelVal == "" && cfg != nil {
			modelVal = strings.TrimSpace(cfg.GetString(e.Model))
		}
	}
	hasModel := !modelNeeded || modelVal != ""
	keyed := e.KeyEnv == "" || (cfg != nil && strings.TrimSpace(cfg.Getenv(e.KeyEnv)) != "")
	st := EngineStanding{
		Engine:      e,
		Supported:   supported,
		Installed:   installed,
		ModelNeeded: modelNeeded,
		Model:       hasModel,
		Keyed:       keyed,
	}
	switch {
	case !installed && !supported:
		st.Missing = e.Title + " has no build for this computer."
	case modelNeeded && !hasModel:
		phrase := speechconfig.DefaultPhrase
		if cfg != nil {
			phrase = WakePhrase(cfg)
		}
		st.Missing = fmt.Sprintf("%s is missing a model file for %q.", e.Title, phrase)
	case !keyed:
		st.Missing = e.Title + " is missing " + e.KeyEnv + "."
	case !installed:
		st.Missing = e.Title + " is not installed."
	default:
		st.Ready = true
	}
	return st
}

// EngineStandings returns readiness standings for all registered wake-word engines under cfg.
func (s *Speech) EngineStandings(cfg *config.Config) []EngineStanding {
	engines := s.Engines(cfg)
	settings := WakeSettings(cfg)
	out := make([]EngineStanding, 0, len(engines))
	for _, e := range engines {
		out = append(out, evaluateEngineStanding(s, cfg, settings, e))
	}
	return out
}

// EngineStanding returns the readiness standing for the named wake-word engine under cfg.
func (s *Speech) EngineStanding(cfg *config.Config, name string) (EngineStanding, bool) {
	e, ok := s.Engine(cfg, name)
	if !ok {
		return EngineStanding{}, false
	}
	return evaluateEngineStanding(s, cfg, WakeSettings(cfg), e), true
}

// WakeEngine resolves wake_word.provider (or "auto") to an Engine, preferring supported open-vocabulary engines
// when no model is set, then sorting supported engines by Rank in registration order.
func (r *Registry) WakeEngine(cfg *config.Config, provider string, model bool) (Engine, bool) {
	provider = Normal(provider)
	if provider != "" && provider != speechconfig.AutoWake {
		return r.Engine(cfg, provider)
	}
	engines := r.Engines(cfg)
	builds := func(e Engine) bool { return e.Supported == nil || e.Supported(r.host) }
	if !model {
		for _, engine := range engines {
			if engine.Open && builds(engine) {
				return engine, true
			}
		}
	}
	slices.SortStableFunc(engines, func(a, b Engine) int { return a.Rank - b.Rank })
	for _, engine := range engines {
		if builds(engine) {
			return engine, true
		}
	}
	if len(engines) == 0 {
		return Engine{}, false
	}
	return engines[0], true
}
