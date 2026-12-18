// Package doctor runs installation diagnostics across registered feature checks and applies supported repairs.
package doctor

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	doctorconfig "github.com/nickheyer/icebath/v2/internal/doctor/config"
	"github.com/nickheyer/icebath/v2/pkg/registry"
)

// Status indicates the severity of a finding.
type Status int

const (
	// Check passed with no issues.
	Good Status = iota + 1
	// Informational finding (version, path, size, or unconfigured optional feature).
	Note
	// Non-fatal issue or partial feature degradation.
	Warn
	// Blocking issue that prevents an enabled feature from working.
	Fail
)

// Area groups checks into report sections.
type Area string

const (
	// icebath binary, version, updates, and PATH.
	AreaInstall Area = "install"
	// Host OS, permissions, containers, WSL, Termux, certificates, and disk.
	AreaSystem Area = "system"
	// AreaSettings covers config files, .env, unused keys, and unparseable values.
	AreaSettings Area = "settings"
	// Profile folders, session stores, databases, caches, and backups.
	AreaStorage Area = "storage"
	// Providers, API keys, sign-ins, fallback chains, and helper models.
	AreaModels Area = "models"
	// Connectivity, proxies, IPv6, and peers.
	AreaNetwork Area = "network"
	// Agent tools, terminals, sandboxes, browser, computer use, and web access.
	AreaTools Area = "tools"
	// Packages and managed external programs.
	AreaPrograms Area = "programs"
	// Speech engines, recognizers, wake words, and audio libraries.
	AreaVoice Area = "voice"
	// Chat apps, bot roster, and direct messages.
	AreaChats Area = "chats"
	// Scheduled jobs, runs, webhooks, deliveries, loops, and boards.
	AreaAutomation Area = "automation"
	// MCP servers, skills, extensions, hooks, and memory services.
	AreaExtensions Area = "extensions"
	// Approvals, secret stores, vault, and advisories.
	AreaSafety Area = "safety"
	// Other configured profiles on this host.
	AreaProfiles Area = "profiles"
)

// AreaInfo pairs an area identifier with its display title.
type AreaInfo struct {
	ID    Area
	Title string
}

// Areas returns all report areas in display order.
func Areas() []AreaInfo {
	return []AreaInfo{
		{AreaInstall, "icebath"},
		{AreaSystem, "This computer"},
		{AreaSettings, "Settings"},
		{AreaStorage, "Folders and stores"},
		{AreaModels, "Models"},
		{AreaNetwork, "Network"},
		{AreaTools, "Tools"},
		{AreaPrograms, "Programs"},
		{AreaVoice, "Voice"},
		{AreaChats, "Chat apps"},
		{AreaAutomation, "Automation"},
		{AreaExtensions, "Extensions"},
		{AreaSafety, "Safety"},
		{AreaProfiles, "Profiles"},
	}
}

// place returns the display sort index of a, or len(Areas()) if unknown.
func (a Area) place() int {
	for i, area := range Areas() {
		if area.ID == a {
			return i
		}
	}
	return len(Areas())
}

// Title returns the display title of a, or its raw ID if unknown.
func (a Area) Title() string {
	for _, area := range Areas() {
		if area.ID == a {
			return area.Title
		}
	}
	return string(a)
}

// Reach specifies the external dependencies and side effects of a check.
type Reach int

const (
	// Reads only local files, settings, and programs.
	Local Reach = iota
	// Performs lightweight read-only network checks (such as validating an API key).
	Online
	// Performs real model or speech calls that may incur cost or latency, running only when requested.
	Live
)

// Finding represents a single diagnostic result row.
type Finding struct {
	Status Status
	// One-line summary in sentence case without a trailing period.
	Text string
	// Secondary metadata shown beside Text (path, version, count).
	Detail string
	// Remediation instructions in complete sentences, or empty if none needed.
	Fix string
	// Optional automated repair callback returning a summary sentence. Repairs run sequentially, followed by a recheck.
	Repair func(ctx context.Context) (string, error)
	// Stable identifier within the check for targeting repairs or dismissals, defaulting to Text.
	Key string
}

// Named returns f.Key if set, otherwise f.Text.
func (f Finding) Named() string {
	if f.Key != "" {
		return f.Key
	}
	return f.Text
}

// Wrong reports whether f is a warning or failure.
func (f Finding) Wrong() bool {
	return f.Status == Warn || f.Status == Fail
}

// Check defines a single diagnostic check registered by a feature.
type Check struct {
	// Unique dot-delimited name prefixed by the feature (e.g., sessions.store).
	Name string
	// Display heading for findings from this check.
	Title string
	Area  Area
	// Sort order within Area (lowest first).
	Order int
	Reach Reach
	// Per-check timeout, defaulting to the timeout for its Reach when zero.
	Limit time.Duration
	// Grace extends the repair timeout for remote window checks so timeout findings from the
	// window arrive before the server gives up.
	Grace time.Duration
	// Window marks checks specific to a window's local terminal (shortcuts, notifications, image
	// rendering). A remote server excludes its own window checks and runs the calling window's
	// checks instead (Ask.Joined).
	Window bool
	// Executes the check against cfg. Returned errors are reported as check failures.
	Run func(ctx context.Context, cfg *config.Config) ([]Finding, error)
}

// Ref returns the stable "<check>/<finding>" reference for f.
func (c Check) Ref(f Finding) string {
	return c.Name + "/" + f.Named()
}

type Registrant interface {
	// Checks returns the checks available for cfg. Expensive work should run inside Check.Run.
	Checks(cfg *config.Config) []Check
}

// Checks is a static slice of checks implementing Registrant.
type Checks []Check

func (c Checks) Checks(*config.Config) []Check { return c }

type Registry struct {
	registrants registry.List[Registrant]
	// Parent Doctor instance when nested, nil on the root registry.
	host *Doctor
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

func (r *Registry) Checks(cfg *config.Config) []Check {
	var checks []Check
	for _, registrant := range r.registrants.All() {
		checks = append(checks, registrant.Checks(cfg)...)
	}
	return checks
}

// Host returns the parent Doctor instance for this registry.
func (r *Registry) Host() *Doctor {
	return r.host
}

// Doctor coordinates registered diagnostic checks and sequential repairs.
type Doctor struct {
	Registry
	// Coordinates parallel read checks against exclusive sequential repairs across concurrent runs.
	repairing sync.RWMutex
}

// New creates a Doctor with built-in system checks and registers its settings.
func New(cfg *config.Config) *Doctor {
	doctorconfig.Register(cfg)
	d := &Doctor{}
	d.Registry.host = d
	d.Register(system{})
	return d
}

// Register adds a registrant, wiring nested registries to d.
func (d *Doctor) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
	}
	d.Registry.Register(registrant)
}

// checkName matches dot-delimited check names starting with a lowercase feature segment.
var checkName = lazyRegexp(`^[a-z0-9][a-z0-9_-]*(\.[^\s/.]+)+$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// all collects and validates all registered checks for cfg.
func (d *Doctor) all(cfg *config.Config) []Check {
	checks := d.Registry.Checks(cfg)
	seen := map[string]bool{}
	for _, check := range checks {
		switch problem := check.Problem(); {
		case problem != "":
			panic("doctor: " + problem)
		case seen[check.Name]:
			panic("doctor: duplicate check name " + check.Name)
		}
		seen[check.Name] = true
	}
	return checks
}

// Problem validates c and returns an error description if its name, title, area, or Run callback
// is invalid, or "" if valid. Invalid built-in checks panic on registration, while invalid checks
// sent by a remote window are rejected.
func (c Check) Problem() string {
	switch {
	case !checkName().MatchString(c.Name):
		return fmt.Sprintf("check name %q must use lowercase feature prefix and dot-separated segments", c.Name)
	case c.Title == "":
		return "check " + c.Name + " is missing a title"
	case c.Area.place() == len(Areas()):
		return "check " + c.Name + " has an unknown area"
	case c.Run == nil:
		return "check " + c.Name + " has nil Run"
	}
	return ""
}
