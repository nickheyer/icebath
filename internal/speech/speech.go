// Speech: the voices that read text aloud, the recognizers that turn speech into text and the engines that hear a wake word, each a
// plugin, with the pipelines every surface shares around them
package speech

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	speechpackages "github.com/nickheyer/icebath/v2/internal/speech/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// What a speech plugin adds for the profile of the settings: voices, recognizers and wake engines, such as those of programs its settings
// name and of the extensions it installed
type Registrant interface {
	Voices(cfg *config.Config) []Voice
	Recognizers(cfg *config.Config) []Recognizer
	Engines(cfg *config.Config) []Engine
}

// Services fixed once they are registered, whatever the profile
type Services struct {
	Speakers    []Voice
	Recognizing []Recognizer
	Waking      []Engine
}

func (s Services) Voices(*config.Config) []Voice           { return s.Speakers }
func (s Services) Recognizers(*config.Config) []Recognizer { return s.Recognizing }
func (s Services) Engines(*config.Config) []Engine         { return s.Waking }

// Registrant that connects chat apps, which says which apps there are and the kind of file each plays as a voice message: the settings of
// speech name every app where they keep something for each, and what is read aloud for an app is made a voice message it plays
type Chats interface {
	// The chat apps of the profile of the settings as choices, by the name the sessions of each record as their source
	ChatApps(cfg *config.Config) []config.Option
	// How the names of the files the app of the name plays as voice messages end, such as ogg, m4a or amr. Empty for an app that says
	// none
	VoiceFormat(cfg *config.Config, app string) string
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Speech
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Voices of the profile, a name an earlier voice took never given to a later one, so an extension or a program of yours never shadows a built
// in voice. The voices of a voice's catalog offered in its pickers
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

// Recognizers of the profile, a name an earlier recognizer took never given to a later one, as with the voices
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

// Wake engines of the profile, a name or alias an earlier engine took never given to a later one, so an extension never shadows a built in
// engine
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

// Host the registry is nested in, through which surfaces speak, transcribe and listen
func (r *Registry) Host() *Speech {
	return r.host
}

// Every registrant, those of nested registries in their place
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

// Lower case name with its spaces trimmed, as the settings name services
func Normal(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Voice of the name for the profile, the first registered of a name winning so a program of yours never shadows a built in one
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

// Wake engine of the profile a name or one of its aliases picks
func (r *Registry) Engine(cfg *config.Config, name string) (Engine, bool) {
	name = Normal(name)
	for _, engine := range r.Engines(cfg) {
		if engine.Name == name || slices.Contains(engine.Aliases, name) {
			return engine, true
		}
	}
	return Engine{}, false
}

// Variables the voices and the recognizers of the profile read their keys from, then the Picovoice access key when a wake engine of the
// profile needs it, each once in the order met: what the terminal keeps from every command of the profile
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
	if slices.ContainsFunc(r.Engines(cfg), func(engine Engine) bool { return engine.Key }) {
		add(speechconfig.AccessKeyEnv)
	}
	return names
}

// Names of the chat apps upload limits can be set for, with what a user calls each: the entry that covers every app not named on
// its own, the apps speech knows the limits of, and every other chat app the registrants that connect apps say there is, what an app
// says of itself standing over what speech calls it
func (s *Speech) chatApps() []config.Option {
	options := []config.Option{{Value: "default", Title: "Other apps", About: "Chat apps without their own limit"}}
	for _, name := range slices.Sorted(maps.Keys(platformLimits)) {
		if name != "default" {
			options = append(options, config.Option{Value: name, Title: appTitles[name]})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(bubblePlatforms)) {
		if _, limited := platformLimits[name]; !limited {
			options = append(options, config.Option{Value: name, Title: appTitles[name]})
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

// The kind of file the chat app plays as a voice message, as the first registrant that connects apps and names one says, otherwise as
// speech knows the app. Empty for none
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
	if bubblePlatforms[app] {
		return "ogg"
	}
	return ""
}

// Speech of every profile: the services the plugins registered, and what they run on
type Speech struct {
	Registry
	config      *config.Config
	packages    *packages.Packages
	terminal    *terminal.Terminal
	providers   *provider.Registry
	credentials *credentials.Registry
	transports  *transport.Registry
	tasks       *auxiliary.Registry
	// Fires pre_transcription before each recording is transcribed
	hooks *hooks.Hooks
	// Tools whose guards refuse the files speech is asked to write or read, such as credential stores
	guard  *tools.Registry
	leases leases
	// Programs and Python sets the readings of how services stand looked up lately
	recent recent
}

func New(cfg *config.Config, pk *packages.Packages, tm *terminal.Terminal, p *provider.Registry, cr *credentials.Registry, t *transport.Registry,
	ax *auxiliary.Auxiliary, hk *hooks.Hooks, tl *tools.Registry) *Speech {
	s := &Speech{config: cfg, packages: pk, terminal: tm, providers: p, credentials: cr, transports: t, tasks: &ax.Registry,
		hooks: hk, guard: tl}
	s.Registry.host = s
	speechconfig.Register(cfg, s.voiceOptions, s.streamerOptions, s.recognizerOptions, s.engineOptions, s.chatApps)
	// No write keeps a program of yours that can't run, whichever way it comes
	for _, programs := range []Programs{s.SpeechPrograms(), s.RecognitionPrograms()} {
		cfg.Guard(programs.Table, programs.Guard())
	}
	speechpackages.Register(pk, cfg)
	ax.Register(tasks{})
	return s
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (s *Speech) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Voices of the profile whose settings are read
func (s *Speech) voiceOptions(values *config.Config) []config.Option {
	var options []config.Option
	for _, voice := range s.Voices(values) {
		options = append(options, config.Option{Value: voice.Name, Title: voice.Title, About: voice.About})
	}
	return options
}

// Voices of the profile whose settings are read that speak while a reply is still being written, in the order Any that can tries them
func (s *Speech) streamerOptions(values *config.Config) []config.Option {
	voices := slices.DeleteFunc(s.Voices(values), func(v Voice) bool { return v.Stream == nil })
	slices.SortStableFunc(voices, func(a, b Voice) int { return a.Stream.Rank - b.Stream.Rank })
	var options []config.Option
	for _, voice := range voices {
		options = append(options, config.Option{Value: voice.Name, Title: voice.Title, About: voice.About})
	}
	return options
}

// Automatic, then the recognizers of the profile whose settings are read in the order of their rank, those of no rank after in the order
// registered
func (s *Speech) recognizerOptions(values *config.Config) []config.Option {
	options := []config.Option{{Value: speechconfig.AutoRecognizer, Title: "Automatic", About: "The first service that is ready, those on this computer first"}}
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

// Automatic, then the wake listeners of the profile whose settings are read, each with its other names
func (s *Speech) engineOptions(values *config.Config) []config.Option {
	options := []config.Option{{Value: speechconfig.AutoWake, Title: "Automatic", About: "Sherpa, or openWakeWord once you give it a model file"}}
	for _, engine := range s.Engines(values) {
		options = append(options, config.Option{Value: engine.Name, Title: engine.Title, About: engine.About})
		for _, alias := range engine.Aliases {
			options = append(options, config.Option{Value: alias, Title: engine.Title, About: "Another name for " + engine.Title})
		}
	}
	return options
}

// Package host of this machine, which installs and finds the programs, libraries and Python sets speech runs on
func (s *Speech) Packages() *packages.Packages { return s.packages }

// Folder of the settings every profile shares, which this machine's speech caches live under
func (s *Speech) Dir() string { return s.config.Dir() }

// Settings of the profile with the name, the one in use for none
func (s *Speech) Profile(name string) (*config.Config, error) {
	return s.config.Of(name)
}

// Helper models of a profile routed by its own settings, for a job no session runs
func (s *Speech) helpers(cfg *config.Config) *auxiliary.Client {
	return &auxiliary.Client{Tasks: s.tasks, Config: cfg, Providers: s.providers, Transports: s.transports, Credentials: s.credentials}
}

// Job of a profile outside a session: its own helper models, no surface of a chat app, the paths it touches guarded as the tools guard them
func (s *Speech) Job(cfg *config.Config) *Job {
	return &Job{Speech: s, Config: cfg, Aux: s.helpers(cfg),
		Unwritable: func(path string) string { return s.guard.Unwritable(cfg, path) },
		Unreadable: func(path string) string { return s.guard.Unreadable(cfg, path) }}
}

// Job of a profile for one reading of how its voices and recognizers stand, such as a page of Voice: each program, Python set, provider,
// credential of a kind of provider and standing of a service its checks ask for looked up once, the programs on its search path and the
// Python sets those a reading of a moment before found, and the credentials glanced at, nothing renewed or probed while the page waits
func (s *Speech) Reading(cfg *config.Config) *Job {
	j := s.Job(cfg)
	j.survey = &survey{
		programs:    sync.OnceValue(func() *lookups[string] { return kept(&s.recent, &s.recent.programs, j.searchPath()) }),
		pythons:     kept(&s.recent, &s.recent.pythons, ""),
		unsupported: kept(&s.recent, &s.recent.unsupported, ""),
	}
	return j
}

// What one piece of speech work is done for: the profile, its helper models and the surface the result goes to
type Job struct {
	Speech *Speech
	Config *config.Config
	// Helper models, for the tags some voices add to text. Those of the profile when the job runs in no session
	Aux *auxiliary.Client
	// Surface the speech is delivered on, such as telegram, which takes Ogg Opus voice bubbles. Empty for this machine
	Platform string
	// Why a file the job is asked to write, or to read, may not be touched, such as a credential store. nil where nothing guards paths
	Unwritable, Unreadable func(path string) string
	// What the reading the job is for looked up, nil for a job that looks everything up as it is asked and takes each credential as a call
	// about to use it does
	survey *survey
	// Context of the request the job is for, nil for a job of no request
	ctx context.Context
}

// Text setting of a service with its spaces trimmed, the fallback when it is empty
func (j *Job) Text(key, fallback string) string {
	return cmp.Or(strings.TrimSpace(j.Config.GetString(key)), fallback)
}

// Number setting as a float, the integers YAML gives included
func (j *Job) Float(key string) float64 {
	return Number(j.Config.Get(key))
}

// Seconds a setting kept as a plain number holds: its number counts the unit, text such as 500ms or 2m is read as a length. A setting
// declared a length of time is read with Config.GetDuration, by its own unit
func (j *Job) Seconds(key string, unit time.Duration) float64 {
	return Seconds(j.Config.Get(key), unit)
}

// Seconds a length of time holds: a number counts the unit, text such as 500ms or 2m is read as a length
func Seconds(value any, unit time.Duration) float64 {
	length, _ := config.Length(value, unit)
	return length.Seconds()
}

// Variable of the profile's environment: its own, its .env, its secret stores, then this process's
func (j *Job) Getenv(name string) string {
	return strings.TrimSpace(j.Config.Getenv(name))
}

// Job of the profile this process runs in, for what a client does on its own machine such as running a player
func (s *Speech) Local() *Job {
	return s.Job(s.config)
}
