// The doctor: icebath examining this install and saying, finding by finding, what is right, what is wrong and what to do, and repairing
// what it can when asked. What there is to check is brought by the features themselves, each registering the checks of what it has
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

// How a finding stands
type Status int

const (
	// Nothing is wrong
	Good Status = iota + 1
	// A fact worth knowing: a version, a size, where something is, a feature not set up that nobody asked for
	Note
	// Something is wrong that icebath works around, or that stops a feature the user turned on only in part
	Warn
	// Something is wrong that stops a feature the user uses
	Fail
)

// Part of the report a check is listed under
type Area string

const (
	// icebath itself: the program, its version and updates, the command on PATH
	AreaInstall Area = "install"
	// This computer: the operating system, its permissions, containers, WSL, Termux, certificates, disk
	AreaSystem Area = "system"
	// AreaSettings covers config files, .env, unused keys and values that do not parse
	AreaSettings Area = "settings"
	// Folders and stores: profile folders, session stores, databases, caches, backups
	AreaStorage Area = "storage"
	// Providers, keys, sign-ins, the fallback chain, helper models
	AreaModels Area = "models"
	// Connectivity, proxies, IPv6, peers
	AreaNetwork Area = "network"
	// The agent's tools and what they need: terminals, sandboxes, the browser, computer use, the web
	AreaTools Area = "tools"
	// Packages and programs icebath installs or needs
	AreaPrograms Area = "programs"
	// Speech, recognizers, wake words, audio libraries
	AreaVoice Area = "voice"
	// Chat apps, the bot roster, direct messages
	AreaChats Area = "chats"
	// Scheduled jobs, runs, webhooks, deliveries, loops, boards
	AreaAutomation Area = "automation"
	// MCP servers, skills, extensions, hooks, memory services
	AreaExtensions Area = "extensions"
	// Approvals, secret stores, the vault, advisories
	AreaSafety Area = "safety"
	// The other profiles of this computer
	AreaProfiles Area = "profiles"
)

// Heading of an area
type AreaInfo struct {
	ID    Area
	Title string
}

// Every area in the order the report shows them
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

// Place of an area among the areas, past the last for one that is not known
func (a Area) place() int {
	for i, area := range Areas() {
		if area.ID == a {
			return i
		}
	}
	return len(Areas())
}

// What a user calls the area, its name for one that is not known
func (a Area) Title() string {
	for _, area := range Areas() {
		if area.ID == a {
			return area.Title
		}
	}
	return string(a)
}

// How far a check reaches, which decides when it runs
type Reach int

const (
	// Reads this computer only: files, settings, programs
	Local Reach = iota
	// Asks a service over the network something that costs nothing, such as whether a key is accepted
	Online
	// Makes a real call that may cost or take a while, such as a short reply of a model or a voice spoken and heard back: run only when the
	// person asks for live checks
	Live
)

// What a check found, one row of the report
type Finding struct {
	Status Status
	// What was found, one line a user reads, sentence case and no trailing period
	Text string
	// More about it, shown dim beside the line: a path, a version, a count
	Detail string
	// What to do about it, whole sentences. Empty when nothing is to be done
	Fix string
	// Repairs what was found when the user asks for repairs, answering what it did in a sentence. nil when only the user can. Repairs
	// run one at a time, and the check runs again after those of its findings
	Repair func(ctx context.Context) (string, error)
	// Name of the finding within its check, the same from one run to the next, which a dismissal or a repair of it alone names. The text
	// when empty
	Key string
}

// Name of the finding within its check
func (f Finding) Named() string {
	if f.Key != "" {
		return f.Key
	}
	return f.Text
}

// Whether the finding says something is wrong
func (f Finding) Wrong() bool {
	return f.Status == Warn || f.Status == Fail
}

// One thing a feature checks of this install
type Check struct {
	// Name unique across icebath, the name of the feature first, such as sessions.store: the words after /doctor pick checks by it or by
	// its start
	Name string
	// What is checked, as the report heads its findings
	Title string
	Area  Area
	// Place among the checks of its area, lowest first
	Order int
	Reach Reach
	// Longest it may take, the setting of the time checks may take when zero
	Limit time.Duration
	// Checks the profile of the settings and says what it found, no findings saying nothing. An error is a failure of the check itself,
	// shown as a finding of its own. The context ends at the check's deadline and once the user leaves
	Run func(ctx context.Context, cfg *config.Config) ([]Finding, error)
}

// Name of a finding of the check across icebath, as a dismissal keeps it and a repair of it alone names it
func (c Check) Ref(f Finding) string {
	return c.Name + "/" + f.Named()
}

type Registrant interface {
	// Checks of the profile of the settings, such as those of the services it set up besides those every profile has, read quickly: what
	// is slow goes in their Run
	Checks(cfg *config.Config) []Check
}

// Checks fixed once they are registered
type Checks []Check

func (c Checks) Checks(*config.Config) []Check { return c }

type Registry struct {
	registrants registry.List[Registrant]
	// Host the registry is nested in, nil for the host's own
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

// Host the registry is nested in, through which plugins run the checks of a profile themselves
func (r *Registry) Host() *Doctor {
	return r.host
}

// The checks every feature brings and the runs of them: which run, at most how many at once and for how long, the repairs asked for and
// the findings the user dismissed
type Doctor struct {
	Registry
	// Repairs run one at a time across every run, so two never change the same thing at once
	repairing sync.Mutex
}

// The doctor with its own checks, those of this computer
func New(cfg *config.Config) *Doctor {
	doctorconfig.Register(cfg)
	d := &Doctor{}
	d.Registry.host = d
	d.Register(system{})
	return d
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (d *Doctor) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
	}
	d.Registry.Register(registrant)
}

// What a check's name is made of: parts split by dots, the first the feature's in lower case words, digits, dashes and underscores, the
// others with no space and no slash, such as the name of a server the user gave
var checkName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(\.[^\s/.]+)+$`)

// Every check of the profile of the settings, checked as it is read: a name that is not one, one taken twice, one with no title, no area
// known or nothing to run is a mistake of the code
func (d *Doctor) all(cfg *config.Config) []Check {
	checks := d.Registry.Checks(cfg)
	seen := map[string]bool{}
	for _, check := range checks {
		switch {
		case !checkName.MatchString(check.Name):
			panic(fmt.Sprintf("doctor: check name %q is not lower case words split by dots, the feature first", check.Name))
		case seen[check.Name]:
			panic("doctor: check " + check.Name + " is registered twice")
		case check.Title == "":
			panic("doctor: check " + check.Name + " has no title")
		case check.Area.place() == len(Areas()):
			panic("doctor: check " + check.Name + " has an unknown area")
		case check.Run == nil:
			panic("doctor: check " + check.Name + " runs nothing")
		}
		seen[check.Name] = true
	}
	return checks
}
