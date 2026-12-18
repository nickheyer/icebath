// Package status builds the system status report shown in System and /system, aggregating local and remote checks from registered features.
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
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// Depth controls how much detail a status report includes.
type Depth int

const (
	// High-level summary of each feature, such as the active model and connected chat apps
	Brief Depth = iota
	// Complete local state across all sections without external network checks
	Full
	// Complete state plus live network checks such as provider credential verification
	Deep
)

// Ask configures a status report request.
type Ask struct {
	// Profile config to report
	Config *config.Config
	Depth  Depth
}

// Standard section identifiers shared across registrants.
const (
	// Program version, build metadata, install path, and update status
	Icebath = "icebath"
	// Host OS, architecture, CPU, memory, GPU, and container details
	Computer = "computer"
	// icebath directory, active profile, and configured profiles
	Profiles = "profiles"
	// Server address, connected clients, HTTP API, editors, and peers
	Server = "server"
	// Active model, providers, credentials, and helper models
	Models = "models"
	// Agent tools, terminal execution environment, browsers, web search, and computer use
	Tools = "tools"
	// Chat apps, connections, allowlists, and bot roster
	Chats = "chats"
	// Scheduled jobs, runs, webhooks, deliveries, loops, and boards
	Automation = "automation"
	// Sessions, stores, active runs, worktrees, and projects
	Sessions = "sessions"
	// MCP servers, skills, extensions, hooks, and memory services
	Extensions = "extensions"
	// Approvals, secret stores, vault, egress, backups, and audits
	Safety = "safety"
	// Voices, speech recognizers, and wake-word listeners
	Voice = "voice"
	// Image and video generation
	Media = "media"
	// Settings overridden from their defaults
	Settings = "settings"
	// Log files
	Logs = "logs"
)

// sectionHeading is a standard report section's display title and sort order.
type sectionHeading struct {
	title string
	order int
}

// Display title and sort order for standard report sections.
var headings = sync.OnceValue(func() map[string]sectionHeading {
	return map[string]sectionHeading{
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
})

// Section groups related status rows under a single heading.
type Section struct {
	// Section identifier (standard constant or custom lowercase ID)
	Name string
	// Display title and sort order (lower appears first); standard sections use host headings
	Title string
	Order int
	Rows  []Row
	// Window marks a section about a window's own terminal (see Window), which the window builds in its own process.
	Window bool
}

// Row represents a single status line item.
type Row struct {
	// Row label in sentence case, e.g. "Model" or "Scheduled jobs"
	Label string
	// Status value without a trailing period
	Value string
	Mark  Mark
	// Sensitive value (e.g. API key); shown partially masked locally or as "Set" in dumps/chat, prepended to Value
	Secret string
	// Explanatory notes or remediation steps
	Notes []string
	// Nested child rows, e.g. provider accounts
	Rows []Row
}

// Mark indicates the health or status level of a row.
type Mark int

const (
	// Neutral informational fact (version, path, count)
	Plain Mark = iota
	// Configured and working
	Good
	// Disabled or not configured
	Off
	// Working with a warning or non-fatal issue
	Warn
	// Failing or misconfigured
	Bad
)

type Registrant interface {
	// Sections returns status sections for ask at the requested depth, or nil if nothing applies.
	Sections(ctx context.Context, ask Ask) []Section
}

// Logger is implemented by features that expose log files for debug reports.
type Logger interface {
	// Logs returns log files maintained for cfg.
	Logs(cfg *config.Config) []Log
}

// Log describes a feature log file.
type Log struct {
	// Display title, e.g. "Chat apps"
	Title string
	Path  string
	// Number of trailing lines included in debug reports (0 uses the default)
	Lines int
	// Include the full tail capacity alongside the report
	Whole bool
	// Held marks a log written via a long-lived open file descriptor (such as redirected child
	// output or Go crash dumps). Renaming it would leave the writer appending to the moved file,
	// so rotation copies and truncates it in place. Logs written via logs.File, logs.Lines, or
	// logs.Note reopen by path and leave Held false.
	Held bool
}

type Registry struct {
	registrants registry.List[Registrant]
	// Parent Status host when nested (nil on the root registry)
	host *Status
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host returns the parent Status host when nested, allowing plugins to query the status report.
func (r *Registry) Host() *Status {
	return r.host
}

// Sections returns sections from all registered features in registration order.
func (r *Registry) Sections(ctx context.Context, ask Ask) []Section {
	var sections []Section
	for _, registrant := range r.registrants.All() {
		sections = append(sections, registrant.Sections(ctx, ask)...)
	}
	return sections
}

// Logs returns deduplicated log files maintained by registered Loggers for cfg.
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

// all flattens nested registries in registration order.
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

// Window wraps registrant to mark its sections as terminal-local (shortcuts, notifications, image
// rendering). Remote servers replace their own window sections with the calling window's sections
// (Windows), and connected windows build only these sections when queried (Windowed).
func Window(registrant Registrant) Registrant {
	return windowed{registrant}
}

// windowed wraps a Registrant providing terminal-local sections.
type windowed struct {
	Registrant
}

func (w windowed) Sections(ctx context.Context, ask Ask) []Section {
	sections := w.Registrant.Sections(ctx, ask)
	for i := range sections {
		sections[i].Window = true
	}
	return sections
}

// Logs forwards to the wrapped registrant if it implements Logger.
func (w windowed) Logs(cfg *config.Config) []Log {
	if logger, ok := w.Registrant.(Logger); ok {
		return logger.Logs(cfg)
	}
	return nil
}

// Windows queries a connected window for its terminal-local status sections over StatusWindowService.
type Windows interface {
	// Joins reports whether ctx belongs to a window with an active ask stream.
	Joins(ctx context.Context) bool
	// Sections fetches the window's status sections along with its late and broken counts.
	// answered is false if the window did not respond before ctx expired.
	Sections(ctx context.Context, cfg *config.Config, depth Depth, form Form, section string) (sections []Section, late, broken int, answered bool)
}

// Standard reports whether name is one of the report's standard sections, which every process's features share.
func Standard(name string) bool {
	_, ok := headings()[name]
	return ok
}

// Status aggregates feature status sections and host diagnostics into reports.
type Status struct {
	Registry
	config *config.Config
	// Process start time reported in the host section
	started time.Time
	// windows asks the calling window for its own sections, or is nil.
	windows Windows
}

func New(cfg *config.Config) *Status {
	statusconfig.Register(cfg)
	s := &Status{config: cfg, started: time.Now()}
	s.Registry.host = s
	return s
}

// Register adds a registrant, attaching the host pointer when registrant is a nested Registry.
func (s *Status) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Form controls how sensitive values are displayed in a report.
type Form int

const (
	// Show only the first and last four characters of secrets (for local terminal display)
	Ends Form = iota
	// Show secrets only as "Set" (for pasted dumps and chat output)
	Set
)

// Report contains the collected sections and timing metadata for a status check.
type Report struct {
	Depth    Depth
	Sections []Section
	// Counts of sections omitted due to timeouts or panics
	Late, Broken int
	// Timestamp when the report was generated
	Read time.Time
}

// Terminal reports whether any registrant provides terminal-local sections (Window) to expose to a remote server.
func (s *Status) Terminal() bool {
	return slices.ContainsFunc(s.all(), func(registrant Registrant) bool {
		_, windows := registrant.(windowed)
		return windows
	})
}

// Join registers the Windows bridge used to fetch terminal-local sections from connected windows.
// Must be called once before the first report.
func (s *Status) Join(windows Windows) {
	s.windows = windows
}

// Report queries all registrants concurrently within the configured timeout and merges their sections.
// When called by a window providing terminal-local sections (Windows), those sections replace this
// process's local window sections, and any window timeouts or errors contribute to Late and Broken.
func (s *Status) Report(ctx context.Context, cfg *config.Config, depth Depth, form Form, section string) Report {
	return s.report(ctx, cfg, depth, form, section, false)
}

// Windowed builds a report containing only this process's terminal-local sections (Window), used
// when answering a remote server's ask.
func (s *Status) Windowed(ctx context.Context, cfg *config.Config, depth Depth, form Form, section string) Report {
	return s.report(ctx, cfg, depth, form, section, true)
}

// report collects sections from this process's registrants: only terminal-local registrants when
// window is true, or all registrants (substituting the calling window's sections when joined).
func (s *Status) report(ctx context.Context, cfg *config.Config, depth Depth, form Form, section string, window bool) Report {
	registrants := append([]Registrant{own{status: s}}, s.all()...)
	joined := !window && s.windows != nil && s.windows.Joins(ctx)
	if window || joined {
		registrants = slices.DeleteFunc(registrants, func(registrant Registrant) bool {
			_, windows := registrant.(windowed)
			return windows != window
		})
	}
	limit := cfg.GetDuration(statusconfig.Timeout)
	if depth == Deep {
		limit = max(limit, cfg.GetDuration(statusconfig.CheckTimeout))
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ask := Ask{Config: cfg, Depth: depth}
	// Track per-registrant results so late responses arriving after the deadline are discarded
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
	// The calling window builds its sections meanwhile, under the same time limit.
	var theirs struct {
		sections     []Section
		late, broken int
		answered     bool
		closed       bool
	}
	if joined {
		group.Go(func() {
			sections, late, broke, ok := s.windows.Sections(ctx, cfg, depth, form, section)
			mu.Lock()
			defer mu.Unlock()
			if !theirs.closed {
				theirs.sections, theirs.late, theirs.broken, theirs.answered = sections, late, broke, ok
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
		// Ignore any results that arrive after the deadline
		answered[i] = true
	}
	if joined {
		// An unresponsive window counts as one late section. Otherwise include its own late and broken counts.
		if theirs.closed = true; theirs.answered {
			report.Late, report.Broken = report.Late+theirs.late, report.Broken+theirs.broken
			kept = append(kept, theirs.sections)
		} else {
			report.Late++
		}
	}
	mu.Unlock()
	var secrets []string
	if cfg != nil {
		secrets = append(Secrets(cfg), redact.GotOf(cfg.Profile())...)
	}
	report.Sections = merged(kept, section, form, secrets)
	return report
}

// asked invokes registrant.Sections and recovers from panics.
func asked(ctx context.Context, registrant Registrant, ask Ask) (sections []Section, broke bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("part", fmt.Sprintf("%T", registrant)).Str("panic", fmt.Sprint(p)).Msg("An install report section panicked")
			sections, broke = nil, true
		}
	}()
	return registrant.Sections(ctx, ask), false
}

// merged combines sections by name, applies standard headings, redacts secrets, and sorts by display order.
func merged(answers [][]Section, only string, form Form, secrets []string) []Section {
	var out []Section
	at := map[string]int{}
	named := headings()
	for _, sections := range answers {
		for _, section := range sections {
			if only != "" && section.Name != only {
				continue
			}
			if heading, ok := named[section.Name]; ok {
				section.Title, section.Order = heading.title, heading.order
			}
			section.Title = cmp.Or(section.Title, section.Name)
			section.Rows = shown(section.Rows, form, secrets)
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

// Chosen returns the display title for a configured option value, or the raw value if not mapped.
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

// Named returns standard report sections in display order.
func Named() []Section {
	var out []Section
	for name, heading := range headings() {
		out = append(out, Section{Name: name, Title: heading.title, Order: heading.order})
	}
	slices.SortFunc(out, func(a, b Section) int { return cmp.Compare(a.Order, b.Order) })
	return out
}
