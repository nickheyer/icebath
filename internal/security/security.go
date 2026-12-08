// Package security is the security audit: what makes this installation unsafe as each feature is set up, the known flaws and malware of
// the packages it runs, and what to do about each, which icebath puts right itself where it can. It audits when a user asks, as a server
// starts and every while after, and tells the user what it found
package security

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityconfig "github.com/nickheyer/icebath/v2/internal/security/config"
	"github.com/nickheyer/icebath/v2/pkg/registry"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How serious a finding is, most serious last
type Severity int

const (
	// An advisory whose record says no severity
	Unknown Severity = iota
	// Worth knowing, little harm on its own
	Low
	// Harm needs something more, such as a stranger who already got in
	Medium
	// Others can read your keys or run commands as you once they find it
	High
	// Anyone who finds it runs commands as you, or it is known malware
	Critical
)

// Names of the severities as reports and requests write them, least serious first
var severities = []string{"unknown", "low", "medium", "high", "critical"}

// Name of the severity as reports write it
func (s Severity) String() string {
	if s < Unknown || int(s) >= len(severities) {
		return severities[Unknown]
	}
	return severities[s]
}

// Name of the severity with a capital, as a user reads it at the start of a line
func (s Severity) Title() string {
	return strs.Capital(s.String())
}

func (s Severity) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

func (s *Severity) UnmarshalText(text []byte) error {
	parsed, ok := ParseSeverity(string(text))
	if !ok {
		return fmt.Errorf("%q is not a severity.", text)
	}
	*s = parsed
	return nil
}

// Severity the word names in any case, moderate being medium as OSV writes it. false for a word that names none
func ParseSeverity(word string) (Severity, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "moderate" {
		word = "medium"
	}
	at := slices.Index(severities, word)
	return Severity(max(at, 0)), at >= 0
}

// One thing of the installation a feature checks for what makes it unsafe
type Check struct {
	// Unique across icebath, the feature first and lower case, such as server.address: dismissals and the skip setting name it, and Doctor
	// lists it as security.<name>
	Name string
	// What it looks at, as the report heads it
	Title string
	// It looks at this computer or at what every profile shares, so it says the same for every profile
	Global bool
	// It asks a service over the network, so an audit asked to stay on this computer leaves it out
	Online bool
	// Looks at the installation as the profile of the settings has it: what it found unsafe, none when nothing. An error is the check
	// failing to look, said in the report in place of findings
	Run func(ctx context.Context, cfg *config.Config) ([]Finding, error)
}

// One thing that makes the installation unsafe
type Finding struct {
	// Name of the finding within its check, the same from one audit to the next, such as the name of the server it is of, which a
	// dismissal or a repair of it alone names. Empty for the only finding of a check
	Key      string
	Severity Severity
	// What is unsafe, one line, sentence case, no trailing period
	Title string
	// Why that is unsafe, whole sentences: what someone could do with it
	About string
	// What to do about it, whole sentences, naming the screen or command that does it
	Fix string
	// What Repair does, one sentence said before it runs. Empty with no Repair
	Repairs string
	// Puts it right when the user asks icebath to, answering what it did in a sentence. nil when only the user can
	Repair func(ctx context.Context) (string, error)
}

// A package the installation runs, of an ecosystem OSV knows, asked about its known flaws and malware by the advisories check
type Component struct {
	// Ecosystem as OSV names it, such as Go, npm or PyPI, and the name and version as that ecosystem writes them
	Ecosystem, Name, Version string
	// What has it, as a user reads it, such as the MCP server github
	Source string
	// The same for every profile, such as a package of icebath itself
	Global bool
	// What to do about a flaw of it, whole sentences. To update it to a fixed version when empty. Repairs and Repair as a finding has them
	Fix, Repairs string
	Repair       func(ctx context.Context) (string, error)
}

type Registrant interface {
	// Checks of the profile of the settings, read quickly: what is slow goes in Run
	Checks(cfg *config.Config) []Check
}

// Registrant whose feature runs packages OSV knows. One that only brings packages implements Checks returning nil
type Inventory interface {
	// Packages of the profile of the settings, each with what has it. An error when they could not be listed
	Components(ctx context.Context, cfg *config.Config) ([]Component, error)
}

// A registrant whose checks are fixed once registered
type Checks []Check

func (c Checks) Checks(*config.Config) []Check {
	return c
}

type Registry struct {
	registrants registry.List[Registrant]
	// Host the registry is nested in, nil for the host's own
	host *Security
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host the registry is nested in, through which plugins read the audit
func (r *Registry) Host() *Security {
	return r.host
}

// Every check the registrants bring for the profile of the settings, in the order they were registered, a name taken by an earlier check
// never given to a later one
func (r *Registry) Checks(cfg *config.Config) []Check {
	var out []Check
	for _, registrant := range r.registrants.All() {
		for _, check := range registrant.Checks(cfg) {
			if !slices.ContainsFunc(out, func(c Check) bool { return c.Name == check.Name }) {
				out = append(out, check)
			}
		}
	}
	return out
}

// Every package the registrants run for the profile of the settings, what kept one registrant from listing its own said in the error
func (r *Registry) Components(ctx context.Context, cfg *config.Config) ([]Component, error) {
	var out []Component
	var errs []error
	for _, registrant := range r.all() {
		if inventory, ok := registrant.(Inventory); ok {
			found, err := inventory.Components(ctx, cfg)
			out = append(out, found...)
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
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

// The security audit: the checks every feature brings, the packages they run asked of OSV, the report each profile keeps of its last
// audit, the findings a user dismissed and the repairs icebath makes when asked. And the audit of every profile as a server starts and
// every while after, the user told what it found
type Security struct {
	Registry
	config *config.Config

	mu sync.Mutex
	// What tells the user on a profile something in icebath, nil for nothing
	tell func(profile, text string)
	// One audit of each profile at a time, by its name
	audits map[string]*sync.Mutex
	// The audits of a long-lived server began, which begin once a process
	started bool
}

func New(cfg *config.Config) *Security {
	s := &Security{config: cfg, audits: map[string]*sync.Mutex{}}
	s.Registry.host = s
	securityconfig.Register(cfg, s.options)
	s.Register(Checks(s.own()))
	return s
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (s *Security) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Has the audit tell the user on a profile what it found as a server started, such as in the session in front of a window on it
func (s *Security) Telling(tell func(profile, text string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell = tell
}

// The checks of the profile of the settings as the skip setting offers them, by name with what each looks at
func (s *Security) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, check := range s.Checks(values) {
		options = append(options, config.Option{Value: check.Name, Title: check.Title})
	}
	return options
}

// The checks the host brings itself: the advisories of every package the installation runs, and this computer
func (s *Security) own() []Check {
	return append([]Check{{Name: Advisories, Title: "Known flaws and malware", Online: true, Run: s.advisories}}, system()...)
}

// Lock of the audits of the profile, so two audits of one profile never write its report at once
func (s *Security) lock(profile string) func() {
	s.mu.Lock()
	held, ok := s.audits[profile]
	if !ok {
		held = new(sync.Mutex)
		s.audits[profile] = held
	}
	s.mu.Unlock()
	held.Lock()
	return held.Unlock
}

// How one audit goes
type Audit struct {
	// Checks left out besides those the profile skips, each by its name or the start of names before a dot, such as mcp
	Skip []string
	// The checks that ask a service over the network are left out, so the audit stays on this computer
	Offline bool
}

// Longest one check may look, and the advisories check, which asks OSV about every package
const (
	checkLimit    = 30 * time.Second
	advisoryLimit = 3 * time.Minute
)

// Most checks that look at once
const lookers = 8

// What one check came to as it ran: its findings, and why it could not look
type looked struct {
	check    Check
	findings []Finding
	failure  string
	// What it said it looked at
	notes []string
	// Why it was left out, empty when it ran
	skipped string
}

type noteKey struct{}

// What a check says it looked at, as the audit keeps it while the check runs
type notes struct {
	mu    sync.Mutex
	lines []string
}

// Says in the report what the check running in the context looked at, such as how many packages it asked about, which the report shows
// beside it. Nothing outside a check of an audit
func Looked(ctx context.Context, text string) {
	if kept, ok := ctx.Value(noteKey{}).(*notes); ok {
		kept.mu.Lock()
		defer kept.mu.Unlock()
		kept.lines = append(kept.lines, strs.Full(text))
	}
}

// Whether the check of the name is left out by a skip list, such as the one the settings of the audit keep: its name or a start of it
// before a dot is listed
func Skipped(name string, skips []string) bool {
	for _, skip := range skips {
		skip = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(skip)), ".")
		if skip != "" && (name == skip || strings.HasPrefix(name, skip+".")) {
			return true
		}
	}
	return false
}

// Runs the checks of the profile of the settings: each at most so long, a few at once, one that panics or fails told as failing to look
// and never stopping the others. One the profile or the audit skips, or that asks the network in an audit that stays on this computer,
// left out with why
func (s *Security) run(ctx context.Context, cfg *config.Config, checks []Check, how Audit) []looked {
	out := make([]looked, len(checks))
	skips := cfg.GetStringSlice(securityconfig.Skip)
	slots := make(chan struct{}, lookers)
	var wg sync.WaitGroup
	for i, check := range checks {
		out[i].check = check
		switch {
		case Skipped(check.Name, skips):
			out[i].skipped = "Skipped in the audit settings."
			continue
		case Skipped(check.Name, how.Skip):
			out[i].skipped = "Left out of this audit."
			continue
		case check.Online && how.Offline:
			out[i].skipped = "Asks a service on the internet, which this audit did not."
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			out[i] = s.look(ctx, cfg, check)
		}()
	}
	wg.Wait()
	return out
}

// Runs one check within its time, what it found and said kept, a panic of it told as its failure
func (s *Security) look(ctx context.Context, cfg *config.Config, check Check) (result looked) {
	result.check = check
	limit := checkLimit
	if check.Name == Advisories {
		limit = advisoryLimit
	}
	kept := new(notes)
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, noteKey{}, kept), limit)
	defer cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Str("check", check.Name).Str("stack", string(debug.Stack())).Msgf("A security audit check panicked: %v", recovered)
			result.findings, result.failure = nil, fmt.Sprintf("The check broke as it looked: %v. Tell the people who make icebath.", recovered)
		}
		kept.mu.Lock()
		result.notes = slices.Clone(kept.lines)
		kept.mu.Unlock()
	}()
	if check.Run == nil {
		return result
	}
	findings, err := check.Run(ctx, cfg)
	switch {
	case err != nil && ctx.Err() == context.DeadlineExceeded:
		result.failure = fmt.Sprintf("The check took longer than %s and was stopped.", strs.Span(limit))
	case err != nil:
		result.failure = strs.Full(err.Error())
	default:
		result.findings = findings
	}
	return result
}

// Audits the installation as the profile of the settings has it now, keeps the report in the profile's folder for every icebath to read,
// and hands it back. The findings the profile dismissed are marked so, and count for nothing
func (s *Security) Audit(ctx context.Context, cfg *config.Config, how Audit) (Report, error) {
	defer s.lock(cfg.Profile())()
	report := s.report(cfg, s.run(ctx, cfg, s.Checks(cfg), how))
	if err := save(cfg, report); err != nil {
		return report, err
	}
	return report, nil
}

// The report the checks that ran came to, most serious first, the dismissed ones marked
func (s *Security) report(cfg *config.Config, results []looked) Report {
	dismissed := cfg.GetStringSlice(securityconfig.Dismissed)
	report := Report{Profile: cfg.Profile(), At: time.Now()}
	for _, result := range results {
		ran := Ran{Name: result.check.Name, Title: result.check.Title, Global: result.check.Global, Online: result.check.Online,
			Failure: result.failure, Skipped: result.skipped, Looked: strings.Join(result.notes, " "), Findings: len(result.findings)}
		report.Checks = append(report.Checks, ran)
		for _, finding := range result.findings {
			id := ID(result.check.Name, finding.Key)
			report.Findings = append(report.Findings, Found{ID: id, Check: result.check.Name, CheckTitle: result.check.Title, Key: finding.Key,
				Severity: finding.Severity, Title: finding.Title, About: finding.About, Fix: finding.Fix, Repairs: repairs(finding),
				Dismissed: slices.Contains(dismissed, id), Global: result.check.Global})
		}
	}
	report.order()
	return report
}

// What a repair of the finding does, empty for one only the user can put right
func repairs(finding Finding) string {
	if finding.Repair == nil {
		return ""
	}
	return cmp.Or(strs.Full(finding.Repairs), "Fixes it.")
}

// Id of a finding: the name of its check, and its key after a slash when it has one
func ID(check, key string) string {
	if key == "" {
		return check
	}
	return check + "/" + key
}

// What one repair came to
type Repaired struct {
	ID, Title string
	// What the repair did, and why it failed, empty when it did not
	Said, Failure string
}

// Puts right the findings of the ids that icebath can, every one it can when none is named: the checks they are of look again, each
// repair runs one at a time as the finding stands now, and the whole audit runs again after them so the report kept says how things stand.
// A finding of an id that no longer stands, or that only the user can put right, is told as such
func (s *Security) Repair(ctx context.Context, cfg *config.Config, ids []string) ([]Repaired, Report, error) {
	unlock := s.lock(cfg.Profile())
	checks := s.Checks(cfg)
	if len(ids) > 0 {
		checks = slices.DeleteFunc(checks, func(c Check) bool {
			return !slices.ContainsFunc(ids, func(id string) bool { return id == c.Name || strings.HasPrefix(id, c.Name+"/") })
		})
	}
	results := s.run(ctx, cfg, checks, Audit{})
	standing := map[string]Finding{}
	var order []string
	for _, result := range results {
		for _, finding := range result.findings {
			id := ID(result.check.Name, finding.Key)
			standing[id] = finding
			order = append(order, id)
		}
	}
	dismissed := cfg.GetStringSlice(securityconfig.Dismissed)
	if len(ids) == 0 {
		ids = slices.DeleteFunc(order, func(id string) bool { return standing[id].Repair == nil || slices.Contains(dismissed, id) })
	}
	var out []Repaired
	for _, id := range ids {
		finding, ok := standing[id]
		switch {
		case !ok:
			out = append(out, Repaired{ID: id, Failure: "It is already resolved, so there was nothing to fix."})
			continue
		case finding.Repair == nil:
			out = append(out, Repaired{ID: id, Title: finding.Title, Failure: "This needs a manual fix. " + finding.Fix})
			continue
		}
		said, err := repair(ctx, finding)
		done := Repaired{ID: id, Title: finding.Title, Said: strs.Full(said)}
		if err != nil {
			done.Failure = strs.Full(err.Error())
		}
		out = append(out, done)
	}
	unlock()
	report, err := s.Audit(ctx, cfg, Audit{})
	return out, report, err
}

// Runs the repair of the finding, a panic of it told as its failure
func repair(ctx context.Context, finding Finding) (said string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			said, err = "", fmt.Errorf("The repair broke: %v. Tell the people who make icebath.", recovered)
		}
	}()
	return finding.Repair(ctx)
}

// Dismisses the findings of the ids for the profile of the settings, or takes them back when restore says so, then marks the report kept
// of the profile again: a dismissed finding is still listed, and counts for nothing
func (s *Security) Dismiss(cfg *config.Config, ids []string, restore bool) (Report, error) {
	defer s.lock(cfg.Profile())()
	dismissed := slices.Clone(cfg.GetStringSlice(securityconfig.Dismissed))
	for _, id := range ids {
		switch at := slices.Index(dismissed, id); {
		case restore && at >= 0:
			dismissed = slices.Delete(dismissed, at, at+1)
		case !restore && at < 0:
			dismissed = append(dismissed, id)
		}
	}
	if err := cfg.Set(securityconfig.Dismissed, dismissed); err != nil {
		return Report{}, err
	}
	report, ok := load(cfg)
	if !ok {
		return Report{Profile: cfg.Profile()}, nil
	}
	for i := range report.Findings {
		report.Findings[i].Dismissed = slices.Contains(dismissed, report.Findings[i].ID)
	}
	report.order()
	return report, save(cfg, report)
}

// The report of the last audit of the profile of the settings, the findings it dismissed since marked so. false when it was never audited
func (s *Security) Last(cfg *config.Config) (Report, bool) {
	report, ok := load(cfg)
	if !ok {
		return Report{}, false
	}
	dismissed := cfg.GetStringSlice(securityconfig.Dismissed)
	for i := range report.Findings {
		report.Findings[i].Dismissed = slices.Contains(dismissed, report.Findings[i].ID)
	}
	report.order()
	return report, true
}
