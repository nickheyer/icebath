package guidance

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
)

// matchLimit caps regex matching time per input text.
const matchLimit = time.Second

// Response modes configured via Mode.
const (
	// Allow the write and append guidance to the tool result.
	Warn = "warn"
	// Block the first matching write per file and rule in a session; allow identical retries.
	First = "first"
	// Block every matching write.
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

// Tally counts matches for a rule and outcome.
type Tally struct {
	Rule, Outcome string
	Count         int
}

// Guidance tracks compiled rules, per-session shown warnings, and match tallies.
type Guidance struct {
	// Built-in rules, compiled once the first time a scan or a check for broken patterns needs them.
	rules func() ruleset
	mu    sync.Mutex
	// Warnings already shown per session: (file path, rule name).
	shown map[string]map[[2]string]bool
	// Match counts since startup, keyed by (rule name, outcome).
	tallies map[[2]string]int
}

// ruleset holds the built-in rules whose patterns compiled, and the error of every rule whose pattern failed to compile, keyed by rule
// name.
type ruleset struct {
	rules  []compiled
	broken map[string]string
}

func New() *Guidance {
	return &Guidance{rules: sync.OnceValue(compile), shown: map[string]map[[2]string]bool{}, tallies: map[[2]string]int{}}
}

// compile compiles the built-in rule patterns, logging and leaving out each rule whose pattern fails to compile.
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
	return cfg.GetBool(securityguidanceconfig.Enabled) && !flag(cfg.Getenv("SECURITY_GUIDANCE_DISABLE"))
}

// Mode returns the effective response mode, respecting SECURITY_GUIDANCE_BLOCK.
func Mode(cfg *config.Config) string {
	if flag(cfg.Getenv("SECURITY_GUIDANCE_BLOCK")) {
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
	if flag(cfg.Getenv("SECURITY_GUIDANCE_DISABLE")) && cfg.GetBool(securityguidanceconfig.Enabled) {
		out = append(out, "SECURITY_GUIDANCE_DISABLE disables security guidance")
	}
	if flag(cfg.Getenv("SECURITY_GUIDANCE_BLOCK")) && cfg.GetString(securityguidanceconfig.Mode) != Block {
		out = append(out, "SECURITY_GUIDANCE_BLOCK blocks all dangerous writes")
	}
	return out
}

// flag parses truthy env strings (1, true, yes, on).
func flag(value string) bool {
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

// Brought returns rules matching after that did not match before; PathCheck rules always fire.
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

// Count increments match tallies for each finding and outcome.
func (g *Guidance) Count(findings []Finding, outcome string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, f := range findings {
		g.tallies[[2]string{f.Name, outcome}]++
	}
}

// Tallies returns all recorded match counts since startup.
func (g *Guidance) Tallies() []Tally {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Tally, 0, len(g.tallies))
	for key, count := range g.tallies {
		out = append(out, Tally{Rule: key[0], Outcome: key[1], Count: count})
	}
	return out
}

// Names returns all defined rule names.
func Names() []string {
	out := make([]string, len(Rules))
	for i, rule := range Rules {
		out[i] = rule.Name
	}
	return out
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
