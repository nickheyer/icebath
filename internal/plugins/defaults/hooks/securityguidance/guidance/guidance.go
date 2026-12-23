package guidance

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
)

// matchLimit caps regex matching time per input text.
const matchLimit = time.Second

// Response modes configured via Mode.
const (
	// The write goes through and guidance is appended to the tool result.
	Warn = "warn"
	// The first matching write per file and rule in a session is blocked, and identical retries go through.
	First = "first"
	// Every matching write is blocked.
	Block = "block"
)

// Match outcomes recorded in tallies.
const (
	Warned  = "warned"
	Refused = "refused"
)

// compiled pairs a Rule with its compiled regex.
type compiled struct {
	Rule
	re *regexp2.Regexp
}

// Finding represents a rule that matched a write.
type Finding struct {
	Name, Reminder string
}

// Tally counts how often one rule matched with one outcome in one profile.
type Tally struct {
	Profile, Rule, Outcome string
	Count                  int
}

// Guidance tracks compiled rules, per-session shown warnings, and match tallies.
type Guidance struct {
	// Built-in rules, compiled once the first time a scan or a check for broken patterns needs them.
	rules func() ruleset
	mu    sync.Mutex
	// Warnings already shown per session: (file path, rule name).
	shown map[string]map[[2]string]bool
	// Match counts since the server started, keyed by (profile, rule name, outcome).
	tallies map[[3]string]int
	// Callbacks registered with Listen, keyed by registration order.
	listeners map[int]func(profile string)
	listened  int
}

// ruleset holds the built-in rules with patterns that compiled, and the compile error for every other rule, keyed by rule name.
type ruleset struct {
	rules  []compiled
	broken map[string]string
}

func New() *Guidance {
	return &Guidance{rules: sync.OnceValue(compile), shown: map[string]map[[2]string]bool{}, tallies: map[[3]string]int{},
		listeners: map[int]func(profile string){}}
}

// compile compiles the built-in rule patterns, and logs and leaves out each rule with a pattern that fails to compile.
func compile() ruleset {
	set := ruleset{broken: map[string]string{}}
	for _, rule := range Rules {
		c := compiled{Rule: rule}
		if rule.Pattern != "" {
			re, err := regexp2.Compile(rule.Pattern)
			if err != nil {
				log.Warn().Str("rule", rule.Name).Err(err).Msg("Failed to compile security guidance pattern, skipping rule")
				set.broken[rule.Name] = err.Error()
				continue
			}
			re.MatchTimeout = matchLimit
			c.re = re
		}
		set.rules = append(set.rules, c)
	}
	return set
}

// Broken returns rules with patterns that failed to compile, keyed by rule name.
func (g *Guidance) Broken() map[string]string {
	return g.rules().broken
}

// On reports whether security guidance is enabled via config and not disabled by env.
func On(cfg *config.Config) bool {
	return cfg.GetBool(securityguidanceconfig.Enabled) && !truthy(cfg.Getenv("SECURITY_GUIDANCE_DISABLE"))
}

// Mode returns the effective response mode, respecting SECURITY_GUIDANCE_BLOCK.
func Mode(cfg *config.Config) string {
	if truthy(cfg.Getenv("SECURITY_GUIDANCE_BLOCK")) {
		return Block
	}
	switch mode := cfg.GetString(securityguidanceconfig.Mode); mode {
	case First, Block:
		return mode
	}
	return Warn
}

// Overrides lists active environment variables that override config settings.
func Overrides(cfg *config.Config) []string {
	var out []string
	if truthy(cfg.Getenv("SECURITY_GUIDANCE_DISABLE")) && cfg.GetBool(securityguidanceconfig.Enabled) {
		out = append(out, "SECURITY_GUIDANCE_DISABLE disables security guidance")
	}
	if truthy(cfg.Getenv("SECURITY_GUIDANCE_BLOCK")) && cfg.GetString(securityguidanceconfig.Mode) != Block {
		out = append(out, "SECURITY_GUIDANCE_BLOCK blocks all dangerous writes")
	}
	return out
}

// truthy reports whether an environment value says yes (1, true, yes, on).
func truthy(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// matches evaluates a rule against path and content. Timed-out regexes do not match.
func (c compiled) matches(path, content string) bool {
	if c.PathCheck != nil {
		return c.PathCheck(path)
	}
	if c.PathFilter != nil && !c.PathFilter(path) {
		return false
	}
	for _, sub := range c.Substrings {
		if strings.Contains(content, sub) {
			return true
		}
	}
	if c.re == nil {
		return false
	}
	matched, err := c.re.MatchString(content)
	return err == nil && matched
}

// Scan returns all enabled rules matching content for path within MaxSize.
func (g *Guidance) Scan(cfg *config.Config, path, content string) []Finding {
	if content == "" || len(content) > cfg.GetInt(securityguidanceconfig.MaxSize) {
		return nil
	}
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	var out []Finding
	for _, rule := range g.rules().rules {
		if !slices.Contains(off, rule.Name) && rule.matches(path, content) {
			out = append(out, Finding{Name: rule.Name, Reminder: rule.Reminder})
		}
	}
	return out
}

// Brought returns the rules that match after and did not match before. PathCheck rules always fire.
func (g *Guidance) Brought(cfg *config.Config, path string, before, after string) []Finding {
	was := map[string]bool{}
	for _, f := range g.Scan(cfg, path, before) {
		was[f.Name] = true
	}
	var out []Finding
	for _, f := range g.Scan(cfg, path, after) {
		rule := g.rule(f.Name)
		if !was[f.Name] || rule.PathCheck != nil {
			out = append(out, f)
		}
	}
	return out
}

func (g *Guidance) rule(name string) Rule {
	for _, c := range g.rules().rules {
		if c.Name == name {
			return c.Rule
		}
	}
	return Rule{}
}

// Added extracts added lines from unified diffs or patch payloads, or returns text unchanged.
func Added(text string) string {
	lines := strings.Split(text, "\n")
	patch := slices.ContainsFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "@@") || strings.HasPrefix(line, "*** Begin Patch") || strings.HasPrefix(line, "+++ ")
	})
	if !patch {
		return text
	}
	var added []string
	for _, line := range lines {
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			added = append(added, line[1:])
		}
	}
	return strings.Join(added, "\n")
}

// Fresh filters findings to those not yet shown for (session, path) unless repeat is true.
func (g *Guidance) Fresh(session, path string, findings []Finding, repeat bool) []Finding {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := g.shown[session]
	if seen == nil {
		seen = map[[2]string]bool{}
		g.shown[session] = seen
	}
	var out []Finding
	for _, f := range findings {
		key := [2]string{path, f.Name}
		if repeat || !seen[key] {
			out = append(out, f)
		}
		seen[key] = true
	}
	return out
}

// Forget clears per-session warning history on session close.
func (g *Guidance) Forget(session string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.shown, session)
}

// Count increments the match tallies of profile for each finding with outcome, and tells the listeners.
func (g *Guidance) Count(profile string, findings []Finding, outcome string) {
	if len(findings) == 0 {
		return
	}
	g.mu.Lock()
	for _, f := range findings {
		g.tallies[[3]string{profile, f.Name, outcome}]++
	}
	g.mu.Unlock()
	g.told(profile)
}

// Tallies returns the match counts of every profile since the server started.
func (g *Guidance) Tallies() []Tally {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Tally, 0, len(g.tallies))
	for key, count := range g.tallies {
		out = append(out, Tally{Profile: key[0], Rule: key[1], Outcome: key[2], Count: count})
	}
	return out
}

// Counts returns how often each rule matched in profile since the server started, keyed by rule name and outcome.
func (g *Guidance) Counts(profile string) map[[2]string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[[2]string]int{}
	for key, count := range g.tallies {
		if key[0] == profile {
			out[[2]string{key[1], key[2]}] += count
		}
	}
	return out
}

// Drop forgets the match counts of a deleted profile.
func (g *Guidance) Drop(profile string) {
	g.mu.Lock()
	maps.DeleteFunc(g.tallies, func(key [3]string, _ int) bool { return key[0] == profile })
	g.mu.Unlock()
	g.told(profile)
}

// Move carries the match counts of profile old over to renamed, added to any renamed already has.
func (g *Guidance) Move(old, renamed string) {
	if old == renamed {
		return
	}
	g.mu.Lock()
	moved := map[[3]string]int{}
	for key, count := range g.tallies {
		if key[0] == old {
			moved[[3]string{renamed, key[1], key[2]}] = count
			delete(g.tallies, key)
		}
	}
	for key, count := range moved {
		g.tallies[key] += count
	}
	g.mu.Unlock()
	g.told(old)
	g.told(renamed)
}

// Listen calls fn with the profile whenever its match counts change, until the returned stop is called. fn runs on the goroutine
// that counted the match, so it must return at once.
func (g *Guidance) Listen(fn func(profile string)) (stop func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listened++
	id := g.listened
	g.listeners[id] = fn
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.listeners, id)
	}
}

// told calls every listener with profile, outside the lock.
func (g *Guidance) told(profile string) {
	g.mu.Lock()
	ids := slices.Sorted(maps.Keys(g.listeners))
	listeners := make([]func(profile string), 0, len(ids))
	for _, id := range ids {
		listeners = append(listeners, g.listeners[id])
	}
	g.mu.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// Names returns all defined rule names.
func Names() []string {
	out := make([]string, len(Rules))
	for i, rule := range Rules {
		out[i] = rule.Name
	}
	return out
}

// Find returns the built-in rule named name, matched without regard to letter case.
func Find(name string) (Rule, bool) {
	name = strings.TrimSpace(name)
	at := slices.IndexFunc(Rules, func(rule Rule) bool { return strings.EqualFold(rule.Name, name) })
	if at < 0 {
		return Rule{}, false
	}
	return Rules[at], true
}

// Text formats the guidance block appended to a tool result or block message.
func Text(findings []Finding) string {
	names := make([]string, len(findings))
	for i, f := range findings {
		names[i] = f.Name
	}
	plural := "s"
	if len(findings) == 1 {
		plural = ""
	}
	lines := []string{"", "---", fmt.Sprintf("⚠️ Security guidance: %d pattern%s matched (%s)", len(findings), plural, strings.Join(names, ", ")), ""}
	for _, f := range findings {
		lines = append(lines, f.Reminder, "")
	}
	lines = append(lines, "Pattern matches can be false positives. If the construct is safe in this context, briefly document why in a code comment and "+
		"continue. Otherwise, fix the code before moving on.")
	return strings.Join(lines, "\n")
}
