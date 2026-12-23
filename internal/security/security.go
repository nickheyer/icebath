// Package security implements configuration, host, and package vulnerability audits with automated remediation.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityconfig "github.com/lotekrelay/icebath/v2/internal/security/config"
	"github.com/lotekrelay/icebath/v2/pkg/registry"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Severity ranks the risk level of a security finding.
type Severity int

const (
	// Unknown indicates an advisory without a recorded severity.
	Unknown Severity = iota
	// Low indicates informational or minor exposure.
	Low
	// Medium indicates risk requiring additional preconditions or local access.
	Medium
	// High indicates risk of credential disclosure or arbitrary code execution.
	High
	// Critical indicates unauthenticated code execution or known malware.
	Critical
)

// severities lists severity names in ascending order for serialization.
var severities = []string{"unknown", "low", "medium", "high", "critical"}

// Severities returns every severity name in ascending order.
func Severities() []string {
	return slices.Clone(severities)
}

// String returns the lowercase severity name.
func (s Severity) String() string {
	if s < Unknown || int(s) >= len(severities) {
		return severities[Unknown]
	}
	return severities[s]
}

// Title returns the capitalized severity name.
func (s Severity) Title() string {
	return strs.Capital(s.String())
}

func (s Severity) MarshalText() ([]byte, error) {
	return []byte(s.String()), nil
}

func (s *Severity) UnmarshalText(text []byte) error {
	parsed, ok := ParseSeverity(string(text))
	if !ok {
		return fmt.Errorf("%q is not a valid severity.", text)
	}
	*s = parsed
	return nil
}

// ParseSeverity parses a severity string, treating OSV "moderate" as Medium.
func ParseSeverity(word string) (Severity, bool) {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "moderate" {
		word = "medium"
	}
	at := slices.Index(severities, word)
	return Severity(max(at, 0)), at >= 0
}

// Check is one security audit check a feature registers.
type Check struct {
	// Name identifies the check across every feature: the feature's name, a dot and what it looks at, such as server.address. It is the
	// prefix of its findings' identifiers, what security.skip names (a dot-ended prefix skips every check under it), and the doctor
	// check security.<name>.
	Name string
	// Title is the heading of the check in audit reports.
	Title string
	// Global says the check inspects the server's computer or state every profile shares rather than the profile's settings: its
	// findings are the same in every profile, and a dismissal of one holds for every profile.
	Global bool
	// Online says the check makes network requests, so an offline audit skips it.
	Online bool
	// Run inspects cfg and returns the findings, or an error when it could not look. It makes no change: a change is a finding's Repair.
	Run func(ctx context.Context, cfg *config.Config) ([]Finding, error)
}

// Finding is one security issue a check found.
type Finding struct {
	// Key identifies the finding within its check, or is empty for a check that reports one finding. It stays the same from one audit to
	// the next for the same issue, such as a server or a folder name and never a time or a count, because a dismissal is kept by the
	// finding's identifier (ID).
	Key      string
	Severity Severity
	// Title is a single-line summary without a trailing period.
	Title string
	// About explains the security impact in complete sentences.
	About string
	// Fix explains how to resolve the issue in sentences that name the slash command with its verb, or the setting key, that fixes it,
	// and never a client's screen.
	Fix string
	// Slash is the slash command, with its verb and arguments, that fixes the issue, such as /mcp remove name, or empty when none does.
	// A client offers it as the fix.
	Slash string
	// Setting is the setting key whose value fixes the issue, or empty when no setting does. A client offers that setting as the fix.
	Setting string
	// Repairs summarizes the automatic fix before running Repair, or "" if manual.
	Repairs string
	// Repair applies an automatic fix and returns a summary sentence, or nil if manual. A repair changes a setting or a file, so the
	// server runs it only for the user of an icebath client (securityserver.Lowers).
	Repair func(ctx context.Context) (string, error)
}

// Component represents an installed software package checked against OSV.
type Component struct {
	// Ecosystem (for example, Go, npm, or PyPI), Name, and Version identify the package in OSV.
	Ecosystem, Name, Version string
	// Source describes which feature or server uses the package.
	Source string
	// Global indicates the component is shared across profiles.
	Global bool
	// Fix, Repairs, and Repair override the default update remediation guidance.
	Fix, Repairs string
	Repair       func(ctx context.Context) (string, error)
	// Slash and Setting name the slash command and the setting key that update the package (Finding.Slash, Finding.Setting).
	Slash, Setting string
}

// Registrant is a feature that contributes security checks.
type Registrant interface {
	// Checks returns fast-to-construct security checks for cfg, while expensive work belongs in Run.
	Checks(cfg *config.Config) []Check
}

// Inventory is implemented by registrants that contribute packages for OSV vulnerability checks.
type Inventory interface {
	// Components lists installed packages for cfg, or returns an error if listing failed.
	Components(ctx context.Context, cfg *config.Config) ([]Component, error)
}

// Checks is a static slice of registered security checks.
type Checks []Check

// Checks returns the checks as they are.
func (c Checks) Checks(*config.Config) []Check {
	return c
}

// Registry holds the features that contribute security checks.
type Registry struct {
	registrants registry.List[Registrant]
	// Host the registry is nested in, nil for the host's own
	host *Security
}

// Register appends registrant.
func (r *Registry) Register(registrant Registrant) {
	r.registrants.Register(registrant)
}

// Host returns the parent Security instance for plugins.
func (r *Registry) Host() *Security {
	return r.host
}

// Checks collects deduplicated checks across all registrants in registration order.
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

// Components collects installed components across all Inventory registrants.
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

// Security coordinates audit checks, OSV package scans, report persistence, dismissals, and automatic repairs.
type Security struct {
	Registry
	config *config.Config

	mu sync.Mutex
	// tell delivers background audit notifications for a profile.
	tell func(profile, text string)
	// audits stores per-profile mutexes to serialize report reads and writes.
	audits map[string]*sync.Mutex
	// started guards Start so periodic audits begin once per process.
	started bool
}

// New returns the security audit of the profiles cfg serves, with the checks of its own: known flaws in the packages icebath runs and
// the server's computer.
func New(cfg *config.Config) *Security {
	s := &Security{config: cfg, audits: map[string]*sync.Mutex{}}
	s.Registry.host = s
	securityconfig.Register(cfg, s.options)
	s.Register(Checks(s.own()))
	return s
}

// Register adds a registrant, attaching nested registries to this host.
func (s *Security) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

// Telling registers the callback used for background security notifications.
func (s *Security) Telling(tell func(profile, text string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell = tell
}

// options returns skip-setting options for all checks registered for values.
func (s *Security) options(values *config.Config) []config.Option {
	var options []config.Option
	for _, check := range s.Checks(values) {
		options = append(options, config.Option{Value: check.Name, Title: check.Title})
	}
	return options
}

// own returns built-in host and OSV advisory checks.
func (s *Security) own() []Check {
	return append([]Check{{Name: Advisories, Title: "Known flaws and malware", Online: true, Run: s.advisories}}, system()...)
}

// lock acquires the per-profile audit mutex and returns its unlock function.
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

// Audit configures an audit run.
type Audit struct {
	// Skip lists check names or dot-separated prefixes to exclude in addition to config skips.
	Skip []string
	// Offline skips checks that require network access.
	Offline bool
}

// Timeouts for standard checks and the OSV advisories check.
const (
	checkLimit    = 30 * time.Second
	advisoryLimit = 3 * time.Minute
)

// lookers bounds concurrent check execution.
const lookers = 8

// looked stores the intermediate output of a single check run.
type looked struct {
	check    Check
	findings []Finding
	failure  string
	// Progress notes recorded via Looked.
	notes []string
	// Reason the check was skipped, or "" if executed.
	skipped string
}

type noteKey struct{}

// notes collects thread-safe progress notes recorded by a running check via Looked.
type notes struct {
	mu    sync.Mutex
	lines []string
}

// Looked records a progress note for the currently executing check.
func Looked(ctx context.Context, text string) {
	if kept, ok := ctx.Value(noteKey{}).(*notes); ok {
		kept.mu.Lock()
		defer kept.mu.Unlock()
		kept.lines = append(kept.lines, strs.Full(text))
	}
}

// Skipped reports whether check name matches any entry or prefix in skips.
func Skipped(name string, skips []string) bool {
	for _, skip := range skips {
		skip = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(skip)), ".")
		if skip != "" && (name == skip || strings.HasPrefix(name, skip+".")) {
			return true
		}
	}
	return false
}

// run executes enabled checks concurrently with bounded parallelism, isolating panics and errors.
func (s *Security) run(ctx context.Context, cfg *config.Config, checks []Check, how Audit) []looked {
	out := make([]looked, len(checks))
	skips := cfg.GetStringSlice(securityconfig.Skip)
	slots := make(chan struct{}, lookers)
	var wg sync.WaitGroup
	for i, check := range checks {
		out[i].check = check
		switch {
		case Skipped(check.Name, skips):
			out[i].skipped = "Skipped in audit settings."
			continue
		case Skipped(check.Name, how.Skip):
			out[i].skipped = "Excluded from this audit."
			continue
		case check.Online && how.Offline:
			out[i].skipped = "Requires network access (skipped in offline mode)."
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

// look runs one check with its timeout and panic recovery.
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
			log.Error().Str("check", check.Name).Str("stack", string(debug.Stack())).Msgf("Security check panicked: %v", recovered)
			result.findings, result.failure = nil, fmt.Sprintf("Check failed with panic: %v. Please report this bug.", recovered)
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
		result.failure = fmt.Sprintf("Check timed out after %s.", strs.Span(limit))
	case err != nil:
		result.failure = strs.Full(err.Error())
	default:
		result.findings = findings
	}
	return result
}

// Audit runs all active checks for cfg, marks dismissed findings, persists the report, and returns it.
func (s *Security) Audit(ctx context.Context, cfg *config.Config, how Audit) (Report, error) {
	defer s.lock(cfg.Profile())()
	report := s.report(cfg, s.run(ctx, cfg, s.Checks(cfg), how))
	if err := save(cfg, report); err != nil {
		return report, err
	}
	return report, nil
}

// report assembles and sorts a Report from completed check results.
func (s *Security) report(cfg *config.Config, results []looked) Report {
	dismissed := Dismissed(cfg)
	report := Report{Profile: cfg.Profile(), At: time.Now()}
	for _, result := range results {
		ran := Ran{Name: result.check.Name, Title: result.check.Title, Global: result.check.Global, Online: result.check.Online,
			Failure: result.failure, Skipped: result.skipped, Looked: strings.Join(result.notes, " "), Findings: len(result.findings)}
		report.Checks = append(report.Checks, ran)
		for _, finding := range result.findings {
			id := ID(result.check.Name, finding.Key)
			report.Findings = append(report.Findings, Found{ID: id, Check: result.check.Name, CheckTitle: result.check.Title, Key: finding.Key,
				Severity: finding.Severity, Title: finding.Title, About: finding.About, Fix: finding.Fix, Slash: finding.Slash,
				Setting: finding.Setting, Repairs: repairs(finding), Dismissed: slices.Contains(dismissed, id), Global: result.check.Global})
		}
	}
	report.order()
	return report
}

// Dismissed returns the identifiers of every finding dismissed for cfg's profile: those of the profile's own checks, and those of the
// checks that inspect the server's computer, dismissed for every profile.
func Dismissed(cfg *config.Config) []string {
	return slices.Concat(cfg.GetStringSlice(securityconfig.Dismissed), cfg.GetStringSlice(securityconfig.HostDismissed))
}

// repairs returns the Repair summary string, or "" if no automatic repair exists.
func repairs(finding Finding) string {
	if finding.Repair == nil {
		return ""
	}
	return cmp.Or(strs.Full(finding.Repairs), "Fixes it.")
}

// ID builds a finding ID from check name and optional finding key.
func ID(check, key string) string {
	if key == "" {
		return check
	}
	return check + "/" + key
}

// Repaired records the outcome of a single repair attempt.
type Repaired struct {
	ID, Title string
	// Said summarizes the repair action, and Failure records any error.
	Said, Failure string
}

// Repair runs automatic fixes for the specified finding IDs (or all repairable open findings if empty) and re-audits.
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
	dismissed := Dismissed(cfg)
	if len(ids) == 0 {
		ids = slices.DeleteFunc(order, func(id string) bool { return standing[id].Repair == nil || slices.Contains(dismissed, id) })
	}
	var out []Repaired
	for _, id := range ids {
		finding, ok := standing[id]
		switch {
		case !ok:
			out = append(out, Repaired{ID: id, Failure: "Already resolved. No fix needed."})
			continue
		case finding.Repair == nil:
			out = append(out, Repaired{ID: id, Title: finding.Title, Failure: "Requires manual fix. " + finding.Fix})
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

// repair executes a finding's Repair callback with panic recovery.
func repair(ctx context.Context, finding Finding) (said string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			said, err = "", fmt.Errorf("The repair stopped unexpectedly: %v. This is an icebath bug.", recovered)
		}
	}()
	return finding.Repair(ctx)
}

// Dismiss marks finding IDs as dismissed (or restores them) and updates the persisted report. Each ID must name a registered check: a
// finding of a check that inspects the server's computer (Check.Global) is kept in security_host.dismissed for every profile, any
// other in the profile's security.dismissed. Restoring an ID names a dismissal to remove, so it is taken from both lists.
func (s *Security) Dismiss(cfg *config.Config, ids []string, restore bool) (Report, error) {
	checks := s.Checks(cfg)
	var named, unknown []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		named = append(named, id)
		if !restore && checkOf(checks, id) == nil {
			unknown = append(unknown, strs.Typed(id))
		}
	}
	ids = named
	if len(unknown) > 0 {
		return Report{}, &UnknownError{IDs: unknown}
	}
	defer s.lock(cfg.Profile())()
	own := slices.Clone(cfg.GetStringSlice(securityconfig.Dismissed))
	shared := slices.Clone(cfg.GetStringSlice(securityconfig.HostDismissed))
	for _, id := range ids {
		if restore {
			own = slices.DeleteFunc(own, func(kept string) bool { return kept == id })
			shared = slices.DeleteFunc(shared, func(kept string) bool { return kept == id })
			continue
		}
		into := &own
		if checkOf(checks, id).Global {
			into = &shared
		}
		if !slices.Contains(*into, id) {
			*into = append(*into, id)
		}
	}
	if err := cfg.SetAll(map[string]any{securityconfig.Dismissed: own, securityconfig.HostDismissed: shared}); err != nil {
		return Report{}, err
	}
	report, ok := load(cfg)
	if !ok {
		return Report{Profile: cfg.Profile()}, nil
	}
	dismissed := slices.Concat(own, shared)
	for i := range report.Findings {
		report.Findings[i].Dismissed = slices.Contains(dismissed, report.Findings[i].ID)
	}
	report.order()
	return report, save(cfg, report)
}

// checkOf returns the check among checks whose findings id names, or nil when none does.
func checkOf(checks []Check, id string) *Check {
	for i := range checks {
		if id == checks[i].Name || strings.HasPrefix(id, checks[i].Name+"/") {
			return &checks[i]
		}
	}
	return nil
}

// UnknownError refuses a dismissal of findings no registered check reports.
type UnknownError struct {
	// IDs are the finding identifiers that name no check.
	IDs []string
}

func (e *UnknownError) Error() string {
	return "No security check reports " + strs.And(e.IDs) + ", so nothing was dismissed. /security lists the findings."
}

// Last loads the profile's latest persisted report with current dismissal flags applied.
func (s *Security) Last(cfg *config.Config) (Report, bool) {
	report, ok := load(cfg)
	if !ok {
		return Report{}, false
	}
	dismissed := Dismissed(cfg)
	for i := range report.Findings {
		report.Findings[i].Dismissed = slices.Contains(dismissed, report.Findings[i].ID)
	}
	report.order()
	return report, true
}
