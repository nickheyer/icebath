// Package speech provides the TTS, STT, and wake-word registries and shared audio pipelines.
package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechpackages "github.com/lotekrelay/icebath/v2/internal/speech/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Registrant supplies voices, recognizers, and wake engines for a profile.
type Registrant interface {
	Voices(cfg *config.Config) []Voice
	Recognizers(cfg *config.Config) []Recognizer
	Engines(cfg *config.Config) []Engine
}

// Services registers static voices, recognizers, wake engines, and live voice services independent of profile config.
type Services struct {
	Speakers    []Voice
	Recognizing []Recognizer
	Waking      []Engine
	Talking     []Talker
}

func (s Services) Voices(*config.Config) []Voice           { return s.Speakers }
func (s Services) Recognizers(*config.Config) []Recognizer { return s.Recognizing }
func (s Services) Engines(*config.Config) []Engine         { return s.Waking }

// Chats provides active chat platforms and their preferred voice-message audio formats.
type Chats interface {
	// ChatApps returns configured chat platform options using session source names.
	ChatApps(cfg *config.Config) []config.Option
	// VoiceFormat returns the voice-message file extension (e.g. ogg, m4a, amr) for app, or empty if unsupported.
	VoiceFormat(cfg *config.Config, app string) string
}

type Registry struct {
	registrants []Registrant
	// Parent Speech host for nested registries (nil on the root registry).
	host *Speech
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Voices returns registered voices for cfg with first-registered precedence and catalog pickers attached.
func (r *Registry) Voices(cfg *config.Config) []Voice {
	var out []Voice
	for _, registrant := range r.registrants {
		for _, voice := range registrant.Voices(cfg) {
			if !slices.ContainsFunc(out, func(v Voice) bool { return v.Name == voice.Name }) {
				out = append(out, voice.cataloged())
			}
		}
	}
	return out
}

// Recognizers returns registered recognizers for cfg with first-registered precedence.
func (r *Registry) Recognizers(cfg *config.Config) []Recognizer {
	var out []Recognizer
	for _, registrant := range r.registrants {
		for _, recognizer := range registrant.Recognizers(cfg) {
			if !slices.ContainsFunc(out, func(known Recognizer) bool { return known.Name == recognizer.Name }) {
				out = append(out, recognizer)
			}
		}
	}
	return out
}

// Engines returns registered wake engines for cfg with first-registered name and alias precedence.
func (r *Registry) Engines(cfg *config.Config) []Engine {
	var out []Engine
	var taken []string
	for _, registrant := range r.registrants {
		for _, engine := range registrant.Engines(cfg) {
			if slices.Contains(taken, engine.Name) {
				continue
			}
			engine.Aliases = slices.DeleteFunc(slices.Clone(engine.Aliases), func(alias string) bool { return slices.Contains(taken, alias) })
			taken = append(append(taken, engine.Name), engine.Aliases...)
			out = append(out, engine)
		}
	}
	return out
}

// Host returns the parent Speech instance for this registry.
func (r *Registry) Host() *Speech {
	return r.host
}

// all flattens all registrants, expanding nested registries in order.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Normal trims whitespace and lowercases a service identifier.
func Normal(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Voice returns the registered voice matching name (first-registered wins).
func (r *Registry) Voice(cfg *config.Config, name string) (Voice, bool) {
	name = Normal(name)
	for _, voice := range r.Voices(cfg) {
		if voice.Name == name {
			return voice, true
		}
	}
	return Voice{}, false
}

func (r *Registry) Recognizer(cfg *config.Config, name string) (Recognizer, bool) {
	name = Normal(name)
	for _, recognizer := range r.Recognizers(cfg) {
		if recognizer.Name == name {
			return recognizer, true
		}
	}
	return Recognizer{}, false
}

// Engine returns the registered wake engine matching name or alias.
func (r *Registry) Engine(cfg *config.Config, name string) (Engine, bool) {
	name = Normal(name)
	for _, engine := range r.Engines(cfg) {
		if engine.Name == name || slices.Contains(engine.Aliases, name) {
			return engine, true
		}
	}
	return Engine{}, false
}

// CredentialEnv returns deduplicated environment variable names required by registered voices, recognizers, live voice services, and
// keyed wake engines.
func (r *Registry) CredentialEnv(cfg *config.Config) []string {
	var names []string
	add := func(variables ...string) {
		for _, name := range variables {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	for _, voice := range r.Voices(cfg) {
		add(voice.Setup.Keys...)
	}
	for _, recognizer := range r.Recognizers(cfg) {
		add(recognizer.Setup.Keys...)
	}
	for _, talker := range r.Talkers(cfg) {
		add(talker.Setup.Keys...)
	}
	for _, engine := range r.Engines(cfg) {
		add(engine.KeyEnv)
	}
	return names
}

// chatApps returns chat platform options for delivery profile settings, combining built-in and registered platforms.
func (s *Speech) chatApps() []config.Option {
	options := []config.Option{{Value: "default", Title: "Other apps", About: "Chat apps without their own limit"}}
	limits, titles, bubbles := platformLimits(), appTitles(), bubblePlatforms()
	for _, name := range slices.Sorted(maps.Keys(limits)) {
		if name != "default" {
			options = append(options, config.Option{Value: name, Title: titles[name]})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(bubbles)) {
		if _, limited := limits[name]; !limited {
			options = append(options, config.Option{Value: name, Title: titles[name]})
		}
	}
	for _, registrant := range s.all() {
		chats, ok := registrant.(Chats)
		if !ok {
			continue
		}
		for _, app := range chats.ChatApps(s.config) {
			at := slices.IndexFunc(options, func(known config.Option) bool { return known.Value == app.Value })
			if at < 0 {
				options = append(options, app)
				continue
			}
			options[at].Title, options[at].About = cmp.Or(app.Title, options[at].Title), cmp.Or(app.About, options[at].About)
		}
	}
	return options
}

// noteFormat returns the preferred voice-message format for the job's platform, or empty if none.
func (j *Job) noteFormat() string {
	app := Normal(j.Platform)
	if app == "" {
		return ""
	}
	for _, registrant := range j.Speech.all() {
		if chats, ok := registrant.(Chats); ok {
			if format := Normal(strings.TrimPrefix(chats.VoiceFormat(j.Config, app), ".")); format != "" {
				return format
			}
		}
	}
	if bubblePlatforms()[app] {
		return "ogg"
	}
	return ""
}

// Speech hosts registered voices, recognizers, wake engines, and shared audio pipelines.
type Speech struct {
	Registry
	config      *config.Config
	packages    *packages.Packages
	terminal    *terminal.Terminal
	providers   *provider.Registry
	credentials *credentials.Registry
	transports  *transport.Registry
	tasks       *auxiliary.Registry
	// Fires pre_transcription hooks before transcribing audio.
	hooks *hooks.Hooks
	// Guards file reads and writes against protected paths such as credential stores.
	guard  *tools.Registry
	leases leases
	// Short-lived cache of program and Python extra checks across consecutive status surveys.
	recent recent
	// life ends when Close begins, which cuts short the background work Go started, and work counts that work.
	lifeMu sync.Mutex
	life   context.Context
	end    context.CancelFunc
	closed bool
	work   sync.WaitGroup
}

// Go runs work in the background with a context that ends when Close begins, and Close waits for it. After Close began it runs nothing
// and returns false.
func (s *Speech) Go(work func(ctx context.Context)) bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closed {
		return false
	}
	if s.life == nil {
		s.life, s.end = context.WithCancel(context.Background())
	}
	life := s.life
	s.work.Go(func() { work(life) })
	return true
}

// Close ends the background work Go started and waits for it.
func (s *Speech) Close() error {
	s.lifeMu.Lock()
	s.closed = true
	end := s.end
	s.lifeMu.Unlock()
	if end != nil {
		end()
	}
	s.work.Wait()
	return nil
}

func New(cfg *config.Config, pk *packages.Packages, tm *terminal.Terminal, p *provider.Registry, cr *credentials.Registry, t *transport.Registry,
	ax *auxiliary.Auxiliary, hk *hooks.Hooks, tl *tools.Registry) *Speech {
	s := &Speech{config: cfg, packages: pk, terminal: tm, providers: p, credentials: cr, transports: t, tasks: &ax.Registry,
		hooks: hk, guard: tl}
	s.Registry.host = s
	speechconfig.Register(cfg, s.voiceOptions, s.streamerOptions, s.recognizerOptions, s.engineOptions, s.chatApps)
	speechconfig.RegisterLive(cfg, s.talkerOptions)
	// Reject invalid user-configured program writes via config guards.
	for _, programs := range []Programs{s.SpeechPrograms(), s.RecognitionPrograms()} {
		cfg.Guard(programs.Table, programs.Guard())
	}
	s.guardChoices(cfg)
	speechpackages.Register(pk, cfg)
	ax.Register(tasks{})
	return s
}

// Register adds a registrant, binding nested registries to this Speech host.
func (s *Speech) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// voiceOptions returns config options for Automatic and all registered voices.
func (s *Speech) voiceOptions(values *config.Config) []config.Option {
	options := []config.Option{{Value: speechconfig.AutoVoice, Title: "Automatic", About: "First ready voice, preferring local engines"}}
	for _, voice := range s.Voices(values) {
		options = append(options, config.Option{Value: voice.Name, Title: voice.Title, About: voice.About})
	}
	return options
}

// streamerOptions returns config options for streaming-capable voices ordered by rank.
func (s *Speech) streamerOptions(values *config.Config) []config.Option {
	voices := slices.DeleteFunc(s.Voices(values), func(v Voice) bool { return v.Stream == nil })
	slices.SortStableFunc(voices, func(a, b Voice) int { return a.Stream.Rank - b.Stream.Rank })
	var options []config.Option
	for _, voice := range voices {
		options = append(options, config.Option{Value: voice.Name, Title: voice.Title, About: voice.About})
	}
	return options
}

// recognizerOptions returns config options for recognizers ordered by auto-selection rank.
func (s *Speech) recognizerOptions(values *config.Config) []config.Option {
	options := []config.Option{{Value: speechconfig.AutoRecognizer, Title: "Automatic", About: "First ready service, preferring local engines"}}
	recognizers := s.Recognizers(values)
	slices.SortStableFunc(recognizers, func(a, b Recognizer) int {
		switch {
		case a.Rank == 0 || b.Rank == 0:
			return cmp.Compare(min(1, b.Rank), min(1, a.Rank))
		}
		return a.Rank - b.Rank
	})
	for _, recognizer := range recognizers {
		options = append(options, config.Option{Value: recognizer.Name, Title: recognizer.Title, About: recognizer.About})
	}
	return options
}

// engineOptions returns config options for wake engines and their aliases.
func (s *Speech) engineOptions(values *config.Config) []config.Option {
	options := []config.Option{{Value: speechconfig.AutoWake, Title: "Automatic", About: "An open-phrase engine, or the best one when a model file is set"}}
	for _, engine := range s.Engines(values) {
		options = append(options, config.Option{Value: engine.Name, Title: engine.Title, About: engine.About})
		for _, alias := range engine.Aliases {
			options = append(options, config.Option{Value: alias, Title: engine.Title, About: "Alias for " + engine.Title})
		}
	}
	return options
}

// Packages returns the host package manager used for runtime dependencies.
func (s *Speech) Packages() *packages.Packages { return s.packages }

// Dir returns the shared configuration directory under which speech caches are stored.
func (s *Speech) Dir() string { return s.config.Dir() }

// Profile loads configuration for name (or the active profile if empty).
func (s *Speech) Profile(name string) (*config.Config, error) {
	return s.config.Of(name)
}

// helpers builds an auxiliary client scoped to cfg for non-session jobs.
func (s *Speech) helpers(cfg *config.Config) *auxiliary.Client {
	return &auxiliary.Client{Tasks: s.tasks, Config: cfg, Providers: s.providers, Transports: s.transports, Credentials: s.credentials}
}

// Job creates a speech Job for cfg with path guards enabled.
func (s *Speech) Job(cfg *config.Config) *Job {
	return &Job{Speech: s, Config: cfg, Aux: s.helpers(cfg),
		Unwritable: func(path string) string { return s.guard.Unprompted(cfg, path) },
		Unreadable: func(path string) string { return s.guard.Unreadable(cfg, path) }}
}

// Reading creates a survey Job that caches program, Python extra, provider, and credential checks for status pages.
func (s *Speech) Reading(cfg *config.Config) *Job {
	j := s.Job(cfg)
	j.survey = &survey{
		programs:    sync.OnceValue(func() *lookups[string] { return kept(&s.recent, &s.recent.programs, j.searchPath()) }),
		pythons:     kept(&s.recent, &s.recent.pythons, ""),
		unsupported: kept(&s.recent, &s.recent.unsupported, ""),
	}
	return j
}

// Job stores the profile config, helper client, target platform, and path guards for a speech operation.
type Job struct {
	Speech *Speech
	Config *config.Config
	// Auxiliary client for voice-tag rewriting (uses profile settings outside sessions).
	Aux *auxiliary.Client
	// Target chat platform (for example, telegram), or empty for local playback.
	Platform string
	// Optional path guards blocking reads or writes to protected files.
	Unwritable, Unreadable func(path string) string
	// Cached survey state when created via Reading (nil on live jobs).
	survey *survey
	// Request context for credential refreshes, or nil.
	ctx context.Context
}

// Text returns the trimmed string setting for key, or fallback if empty.
func (j *Job) Text(key, fallback string) string {
	return cmp.Or(strings.TrimSpace(j.Config.GetString(key)), fallback)
}

// Float returns the numeric setting for key as float64.
func (j *Job) Float(key string) float64 {
	return Number(j.Config.Get(key))
}

// Seconds returns a duration or numeric setting converted to seconds using unit.
func (j *Job) Seconds(key string, unit time.Duration) float64 {
	return Seconds(j.Config.Get(key), unit)
}

// Seconds converts a duration or numeric value to seconds using unit.
func Seconds(value any, unit time.Duration) float64 {
	length, _ := config.Length(value, unit)
	return length.Seconds()
}

// Getenv returns the trimmed value of environment variable name from the profile environment.
func (j *Job) Getenv(name string) string {
	return strings.TrimSpace(j.Config.Getenv(name))
}

// Local returns a Job for the host's active profile.
func (s *Speech) Local() *Job {
	return s.Job(s.config)
}

// wakePhraseLimit is the maximum rune count allowed for a custom wake phrase.
const wakePhraseLimit = 120

// ChooseVoice selects the active voice for cfg, or Automatic when name is empty or "auto".
// It returns the selected voice name, or empty for Automatic.
func (s *Speech) ChooseVoice(cfg *config.Config, name string) (string, error) {
	return s.choose(cfg, speechconfig.TTSProvider, speechconfig.AutoVoice, "voice", name, s.hasVoice)
}

// ChooseRecognizer selects the active speech-to-text service for cfg, or Automatic when name is empty or "auto".
// It returns the selected recognizer name, or empty for Automatic.
func (s *Speech) ChooseRecognizer(cfg *config.Config, name string) (string, error) {
	return s.choose(cfg, speechconfig.STTProvider, speechconfig.AutoRecognizer, "speech-to-text service", name, s.hasRecognizer)
}

// ChooseTalker selects the active live voice service for cfg, or Automatic when name is empty or "auto".
// It returns the selected live voice service name, or empty for Automatic.
func (s *Speech) ChooseTalker(cfg *config.Config, name string) (string, error) {
	return s.choose(cfg, speechconfig.LiveService, speechconfig.AutoLive, "live voice service", name, s.hasTalker)
}

// SetWake updates wake_word.provider, wake_word.phrase, or both atomically for cfg.
// It returns the effective provider and wake phrase after saving.
func (s *Speech) SetWake(cfg *config.Config, provider, phrase *string) (string, string, error) {
	if provider == nil && phrase == nil {
		return "", "", errors.New("Specify a wake word engine, a wake phrase, or both.")
	}
	updates := make(map[string]any, 2)
	if provider != nil {
		resolved, err := s.resolveWakeProvider(cfg, *provider)
		if err != nil {
			return "", "", err
		}
		updates[speechconfig.WakeProvider] = resolved
	}
	if phrase != nil {
		resolved, err := normalizeWakePhrase(*phrase)
		if err != nil {
			return "", "", err
		}
		if resolved == "" {
			updates[speechconfig.WakePhrase] = nil
		} else {
			updates[speechconfig.WakePhrase] = resolved
		}
	}
	if err := cfg.SetAll(updates); err != nil {
		return "", "", err
	}
	current := cmp.Or(Normal(cfg.GetString(speechconfig.WakeProvider)), speechconfig.AutoWake)
	return current, WakePhrase(cfg), nil
}

// hasVoice checks whether name matches a registered voice or a custom text-to-speech program.
func (s *Speech) hasVoice(cfg *config.Config, name string) (string, bool) {
	if voice, ok := s.Voice(cfg, name); ok {
		return voice.Name, true
	}
	if s.SpeechPrograms().Key(cfg, name) != "" {
		return name, true
	}
	return "", false
}

// hasRecognizer checks whether name matches a registered recognizer or a custom speech-to-text program.
func (s *Speech) hasRecognizer(cfg *config.Config, name string) (string, bool) {
	if recognizer, ok := s.Recognizer(cfg, name); ok {
		return recognizer.Name, true
	}
	if s.RecognitionPrograms().Key(cfg, name) != "" {
		return name, true
	}
	return "", false
}

// hasTalker checks whether name matches a registered live voice service.
func (s *Speech) hasTalker(cfg *config.Config, name string) (string, bool) {
	if talker, ok := s.Talker(cfg, name); ok {
		return talker.Name, true
	}
	return "", false
}

// choose validates and stores a voice, recognizer, or live voice service choice.
func (s *Speech) choose(cfg *config.Config, key, auto, what, name string, lookup func(*config.Config, string) (string, bool)) (string, error) {
	chosen, err := resolveChoice(cfg, auto, what, name, lookup)
	if err != nil {
		return "", err
	}
	value := chosen
	if value == "" {
		value = auto
	}
	if err := cfg.Set(key, value); err != nil {
		return "", err
	}
	return chosen, nil
}

// resolveChoice normalizes and validates a speech service selection, returning empty for Automatic.
func resolveChoice(cfg *config.Config, auto, what, name string, lookup func(*config.Config, string) (string, bool)) (string, error) {
	normalized := Normal(name)
	if normalized == "" || normalized == auto {
		return "", nil
	}
	canonical, ok := lookup(cfg, normalized)
	if !ok {
		return "", fmt.Errorf("Unknown %s %q.", what, normalized)
	}
	return canonical, nil
}

// resolveWakeProvider normalizes and validates a wake word engine name or alias.
func (s *Speech) resolveWakeProvider(cfg *config.Config, name string) (string, error) {
	normalized := Normal(name)
	if normalized == "" || normalized == speechconfig.AutoWake {
		return speechconfig.AutoWake, nil
	}
	engine, ok := s.Engine(cfg, normalized)
	if !ok {
		return "", fmt.Errorf("Unknown wake word engine %q.", normalized)
	}
	return engine.Name, nil
}

// normalizeWakePhrase validates and normalizes a custom wake phrase, returning empty to restore the default.
func normalizeWakePhrase(raw string) (string, error) {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) && !unicode.IsSpace(r) }) {
		return "", errors.New("Wake phrase cannot contain control characters.")
	}
	text := strings.ToLower(strs.Line(raw))
	if text == "" {
		return "", nil
	}
	if utf8.RuneCountInString(text) > wakePhraseLimit {
		return "", fmt.Errorf("Wake phrase must be at most %d characters.", wakePhraseLimit)
	}
	if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return "", errors.New("Wake phrase must contain at least one letter or number.")
	}
	return text, nil
}

// guardChoices registers config guards for speech service selection and wake settings while preserving env references.
func (s *Speech) guardChoices(cfg *config.Config) {
	guardChoice := func(key, auto, what string, lookup func(*config.Config, string) (string, bool)) {
		cfg.Guard(key, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
			if value == nil {
				return false, nil
			}
			name, ok := value.(string)
			if !ok {
				return true, fmt.Errorf("The %s must be text.", what)
			}
			if !config.Referencing(name) {
				_, err := s.choose(cfg, key, auto, what, name, lookup)
				return true, err
			}
			used, _ := cfg.Expanded(name).(string)
			if _, err := resolveChoice(cfg, auto, what, used, lookup); err != nil {
				return true, fmt.Errorf("Unknown %s %s.", what, strings.TrimSpace(name))
			}
			return true, cfg.Set(key, name)
		}})
	}
	guardChoice(speechconfig.TTSProvider, speechconfig.AutoVoice, "voice", s.hasVoice)
	guardChoice(speechconfig.STTProvider, speechconfig.AutoRecognizer, "speech-to-text service", s.hasRecognizer)
	guardChoice(speechconfig.LiveService, speechconfig.AutoLive, "live voice service", s.hasTalker)
	cfg.Guard(speechconfig.WakeProvider, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		if value == nil {
			return false, nil
		}
		name, ok := value.(string)
		if !ok {
			return true, errors.New("The wake word engine must be text.")
		}
		if !config.Referencing(name) {
			resolved, err := s.resolveWakeProvider(cfg, name)
			if err != nil {
				return true, err
			}
			return true, cfg.Set(key, resolved)
		}
		used, _ := cfg.Expanded(name).(string)
		if _, err := s.resolveWakeProvider(cfg, used); err != nil {
			return true, fmt.Errorf("Unknown wake word engine %s.", strings.TrimSpace(name))
		}
		return true, cfg.Set(key, name)
	}})
	cfg.Guard(speechconfig.WakePhrase, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		if value == nil {
			return false, nil
		}
		raw, ok := value.(string)
		if !ok {
			return true, errors.New("The wake phrase must be text.")
		}
		if !config.Referencing(raw) {
			resolved, err := normalizeWakePhrase(raw)
			if err != nil {
				return true, err
			}
			if resolved == "" {
				return true, cfg.Set(key, nil)
			}
			return true, cfg.Set(key, resolved)
		}
		used, _ := cfg.Expanded(raw).(string)
		if _, err := normalizeWakePhrase(used); err != nil {
			return true, err
		}
		return true, cfg.Set(key, raw)
	}})
}
