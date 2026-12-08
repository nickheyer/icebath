// The report of this install a user reads in System and /system: what every feature says of itself, from a line or two of each to the
// whole of it and the checks that reach out, its secrets never let out whole, and the setup summary a user pastes when asking for help.
// What there is to say is brought by the features themselves, each registering what it reports of itself
package status

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	statusconfig "github.com/nickheyer/icebath/v2/internal/status/config"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// How much of the install a report says
type Depth int

const (
	// One screen: the line or two a user reads first of each feature, such as the model in use and the chat apps connected
	Brief Depth = iota
	// Every section, each feature whole, read from this computer alone
	Full
	// Every section and the checks that reach out to see how things answer, such as whether a provider takes its key
	Deep
)

// What a report is asked for
type Ask struct {
	// Settings of the profile the report is of
	Config *config.Config
	Depth  Depth
}

// Sections every install has, by name: a registrant reports into the one its facts belong to, so what several features say of one thing
// is read together
const (
	// The program: its version, build, where it is installed, updates
	Icebath = "icebath"
	// This computer: its system, machine, memory, disk, container
	Computer = "computer"
	// The icebath folder, the profile in use and the others
	Profiles = "profiles"
	// The server, what serves where, the windows on it, the HTTP API, editors, peers
	Server = "server"
	// The model in use, providers, keys and sign-ins, helper models
	Models = "models"
	// The agent's tools, the terminal and where commands run, browsers, web search, computer use
	Tools = "tools"
	// Chat apps and their connections, who may write, the bot roster
	Chats = "chats"
	// Scheduled jobs, runs, webhooks, deliveries, loops, boards
	Automation = "automation"
	// Sessions, their stores, what runs now, worktrees, projects
	Sessions = "sessions"
	// MCP servers, skills, extensions, hooks, memory services
	Extensions = "extensions"
	// Approvals, secret stores, the vault, egress, backups, audits
	Safety = "safety"
	// Voices, recognizers, wake words
	Voice = "voice"
	// Images and video
	Media = "media"
	// Settings changed from their defaults
	Settings = "settings"
	// Log files
	Logs = "logs"
)

// Title and place of each section every install has
var headings = map[string]struct {
	title string
	order int
}{
	Icebath:    {"icebath", 10},
	Computer:   {"This computer", 20},
	Profiles:   {"Profiles", 30},
	Server:     {"Server", 40},
	Models:     {"Models", 50},
	Sessions:   {"Sessions", 60},
	Chats:      {"Chat apps", 70},
	Automation: {"Automation", 80},
	Tools:      {"Tools", 90},
	Extensions: {"Extensions", 100},
	Voice:      {"Voice", 110},
	Media:      {"Images and video", 120},
	Safety:     {"Safety", 130},
	Settings:   {"Settings changed", 140},
	Logs:       {"Logs", 150},
}

// One part of a report. Sections of one name are one, their rows in the order the registrants were registered
type Section struct {
	// One of the names above, or a lower case name of its own, which a person asking for one section types
	Name string
	// What a user calls it, and its place among the sections, lower first: the host's for a name above
	Title string
	Order int
	Rows  []Row
}

// One thing a report says
type Row struct {
	// What it is of, sentence case, such as Model or Scheduled jobs
	Label string
	// What it is, in words, no trailing period
	Value string
	Mark  Mark
	// A secret the row tells of, such as an API key, which the host never lets out whole: shown by its ends where the user reads the
	// report on their own computer, only as set where it is pasted or read in a chat. In front of Value, or Value itself when that is
	// empty
	Secret string
	// Whole sentences under it, such as why it does not work and what to do
	Notes []string
	// Rows under it, such as the accounts of a provider
	Rows []Row
}

// How a row stands
type Mark int

const (
	// A fact, no mark: a version, a path, a count
	Plain Mark = iota
	// Set up and working
	Good
	// Not set up or turned off, which is fine
	Off
	// Works, and something needs a look
	Warn
	// Does not work
	Bad
)

type Registrant interface {
	// Sections of the profile of the ask at its depth, none at a depth the registrant has nothing to say at. What could not be read is a
	// row that says so. The context ends as the part's time is up
	Sections(ctx context.Context, ask Ask) []Section
}

// Registrant whose feature keeps log files, which the debug report carries the end of
type Logger interface {
	// Log files the feature keeps for the profile of the settings
	Logs(cfg *config.Config) []Log
}

// A log file of a feature
type Log struct {
	// What a user calls it, such as Chat apps
	Title string
	Path  string
	// Lines of its end the debug report carries, the report's own count when zero
	Lines int
	// Shared whole, as much of its end as one paste holds, beside the report
	Whole bool
}

type Registry struct {
	registrants registry.List[Registrant]
	// Host the registry is nested in, nil for the host's own
	host *Status
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host the registry is nested in, through which plugins read the report of the install
func (r *Registry) Host() *Status {
	return r.host
}

// Every section the registrants report, in the order they were registered
func (r *Registry) Sections(ctx context.Context, ask Ask) []Section {
	var sections []Section
	for _, registrant := range r.registrants.All() {
		sections = append(sections, registrant.Sections(ctx, ask)...)
	}
	return sections
}

// Every log file the registrants keep for the profile of the settings, in the order they were registered, a path named twice listed once
func (r *Registry) Logs(cfg *config.Config) []Log {
	var out []Log
	for _, registrant := range r.all() {
		if logger, ok := registrant.(Logger); ok {
			for _, file := range logger.Logs(cfg) {
				if !slices.ContainsFunc(out, func(l Log) bool { return l.Path == file.Path }) {
					out = append(out, file)
				}
			}
		}
	}
	return out
}

// Every registrant, those of nested registries in their place
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// The report of this install: what each feature says of itself, asked of every registrant at once, and what the host says of the program
// and the computer it runs on
type Status struct {
	Registry
	config *config.Config
	// When this process started, which the report of the program says
	started time.Time
}

func New(cfg *config.Config) *Status {
	statusconfig.Register(cfg)
	s := &Status{config: cfg, started: time.Now()}
	s.Registry.host = s
	return s
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (s *Status) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// How a report shows the secrets its rows tell of
type Form int

const (
	// Read by the user on their own computer: each secret by its first and last four characters
	Ends Form = iota
	// Pasted or read in a chat app: each secret only as set
	Set
)

// A report as a user reads it
type Report struct {
	Depth    Depth
	Sections []Section
	// Parts that did not answer within the time they have, and parts that broke, each left out
	Late, Broken int
	// When it was read
	Read time.Time
}

// The report of the profile of the settings at the depth, every secret shown in the form: of the section the name names, every section
// for none. Every registrant is asked at once, each within the time a part has. One that breaks or answers late is left out and counted
func (s *Status) Report(ctx context.Context, cfg *config.Config, depth Depth, form Form, section string) Report {
	registrants := append([]Registrant{own{status: s}}, s.all()...)
	limit := cfg.GetDuration(statusconfig.Timeout)
	if depth == Deep {
		limit = max(limit, cfg.GetDuration(statusconfig.CheckTimeout))
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ask := Ask{Config: cfg, Depth: depth}
	// What each registrant answered, by its place, and whether it answered at all or broke. Read once the time is up, after which what a
	// late one answers is dropped
	var mu sync.Mutex
	answers := make([][]Section, len(registrants))
	answered := make([]bool, len(registrants))
	broken := make([]bool, len(registrants))
	var group sync.WaitGroup
	for i, registrant := range registrants {
		group.Go(func() {
			sections, broke := asked(ctx, registrant, ask)
			mu.Lock()
			defer mu.Unlock()
			if !answered[i] {
				answers[i], answered[i], broken[i] = sections, true, broke
			}
		})
	}
	all := make(chan struct{})
	go func() {
		group.Wait()
		close(all)
	}()
	select {
	case <-all:
	case <-ctx.Done():
	}
	report := Report{Depth: depth, Read: time.Now()}
	mu.Lock()
	var kept [][]Section
	for i := range registrants {
		switch {
		case !answered[i]:
			report.Late++
		case broken[i]:
			report.Broken++
		default:
			kept = append(kept, answers[i])
		}
		// What answers after this is no part of the report
		answered[i] = true
	}
	mu.Unlock()
	report.Sections = merged(kept, section, form)
	return report
}

// Sections of one registrant, and whether it broke instead, which the log says
func asked(ctx context.Context, registrant Registrant, ask Ask) (sections []Section, broke bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("part", fmt.Sprintf("%T", registrant)).Str("panic", fmt.Sprint(p)).Msg("An install report section panicked")
			sections, broke = nil, true
		}
	}()
	return registrant.Sections(ctx, ask), false
}

// The sections of every registrant as one report: those of one name together, at the place of their heading, every secret shown in the
// form. Of the named section alone when one is named, and none that says nothing
func merged(answers [][]Section, only string, form Form) []Section {
	var out []Section
	at := map[string]int{}
	for _, sections := range answers {
		for _, section := range sections {
			if only != "" && section.Name != only {
				continue
			}
			if heading, ok := headings[section.Name]; ok {
				section.Title, section.Order = heading.title, heading.order
			}
			section.Title = cmp.Or(section.Title, section.Name)
			section.Rows = shown(section.Rows, form)
			if i, ok := at[section.Name]; ok {
				out[i].Rows = append(out[i].Rows, section.Rows...)
				continue
			}
			at[section.Name] = len(out)
			out = append(out, section)
		}
	}
	out = slices.DeleteFunc(out, func(section Section) bool { return len(section.Rows) == 0 })
	slices.SortStableFunc(out, func(a, b Section) int { return cmp.Compare(a.Order, b.Order) })
	return out
}

// What a setting of the profile holds as its row in the settings shows it: the title of the option it holds, otherwise the value itself
func Chosen(cfg *config.Config, key string) string {
	value := cfg.GetString(key)
	if _, setting, ok := cfg.Setting(key); ok && setting.Options != nil {
		for _, option := range setting.Options() {
			if option.Value == value {
				return option.Title
			}
		}
	}
	return value
}

// The sections every install has, in the order a report lists them, each of which a user may ask for alone by its name
func Named() []Section {
	var out []Section
	for name, heading := range headings {
		out = append(out, Section{Name: name, Title: heading.title, Order: heading.order})
	}
	slices.SortFunc(out, func(a, b Section) int { return cmp.Compare(a.Order, b.Order) })
	return out
}
