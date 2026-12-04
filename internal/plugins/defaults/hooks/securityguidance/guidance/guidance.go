// Patterns of dangerous code the agent writes into files, and the guidance it is handed when a write brings one in: the rules compiled
// once, what a write brought in, what each session was shown already, and how often each rule matched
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

// Longest one pattern may take on one text, past which it counts as no match
const matchLimit = time.Second

// Ways the guidance acts on a write that brings a pattern in, as the setting Mode names them
const (
	// The write goes through and the agent is handed the guidance with its result
	Warn = "warn"
	// The first such write of each file and rule in a session is refused with the guidance. The same write again goes through
	First = "first"
	// Every such write is refused with the guidance
	Block = "block"
)

// What came of a match, as the tallies name it
const (
	Warned  = "warned"
	Refused = "refused"
)

// A rule with its pattern compiled once
type compiled struct {
	Rule
	re *regexp2.Regexp
}

// A rule that matched a write
type Finding struct {
	Name, Reminder string
}

// One count of matches: the rule, what came of it, and how many
type Tally struct {
	Rule, Outcome string
	Count         int
}

// The guidance of every profile
type Guidance struct {
	rules []compiled
	// Rules whose pattern did not compile, each with why
	broken map[string]string
	mu     sync.Mutex
	// What each session was shown: the file and the rule
	shown map[string]map[[2]string]bool
	// Matches since the process started, by rule and what came of them
	tallies map[[2]string]int
}

func New() *Guidance {
	g := &Guidance{broken: map[string]string{}, shown: map[string]map[[2]string]bool{}, tallies: map[[2]string]int{}}
	for _, rule := range Rules {
		c := compiled{Rule: rule}
		if rule.Pattern != "" {
			re, err := regexp2.Compile(rule.Pattern)
			if err != nil {
				log.Warn().Str("rule", rule.Name).Err(err).Msg("A rule of security guidance has a pattern that does not compile, so it is left out")
				g.broken[rule.Name] = err.Error()
				continue
			}
			re.MatchTimeout = matchLimit
			c.re = re
		}
		g.rules = append(g.rules, c)
	}
	return g
}

// Rules whose pattern did not compile, by name, each with why
func (g *Guidance) Broken() map[string]string {
	return g.broken
}

// Whether the guidance is on for the profile: its setting, unless SECURITY_GUIDANCE_DISABLE of its environment turns it off
func On(cfg *config.Config) bool {
	return cfg.GetBool(securityguidanceconfig.Enabled) && !flag(cfg.Getenv("SECURITY_GUIDANCE_DISABLE"))
}

// How the guidance acts for the profile: Block when SECURITY_GUIDANCE_BLOCK of its environment says so, otherwise its setting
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

// Variables of the profile's environment that override its settings, each with what it does
func Overrides(cfg *config.Config) []string {
	var out []string
	if flag(cfg.Getenv("SECURITY_GUIDANCE_DISABLE")) && cfg.GetBool(securityguidanceconfig.Enabled) {
		out = append(out, "SECURITY_GUIDANCE_DISABLE turns security guidance off")
	}
	if flag(cfg.Getenv("SECURITY_GUIDANCE_BLOCK")) && cfg.GetString(securityguidanceconfig.Mode) != Block {
		out = append(out, "SECURITY_GUIDANCE_BLOCK refuses every dangerous write")
	}
	return out
}

// Whether a variable holds 1, true, yes or on, in any case
func flag(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Whether a rule fires on the path and the content: a path check on the path alone, otherwise substrings and the pattern once the path
// filter lets the path through. A pattern that runs out of time counts as no match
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

// Rules that fire on the content written to the path, each once, those the profile leaves out skipped. None for empty content or content
// past Largest scanned
func (g *Guidance) Scan(cfg *config.Config, path, content string) []Finding {
	if content == "" || len(content) > cfg.GetInt(securityguidanceconfig.MaxSize) {
		return nil
	}
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	var out []Finding
	for _, rule := range g.rules {
		if !slices.Contains(off, rule.Name) && rule.matches(path, content) {
			out = append(out, Finding{Name: rule.Name, Reminder: rule.Reminder})
		}
	}
	return out
}

// Rules a write brought in: those that fire on what the file holds after it and did not on what it held before. A rule of the path alone
// fires on every write to its path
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
	for _, c := range g.rules {
		if c.Name == name {
			return c.Rule
		}
	}
	return Rule{}
}

// Lines a write adds when its text is a patch, in unified diff or in the patch format of the file tools. The text itself when it is none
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

// Findings the session was not shown yet for the file, now noted as shown. Every finding when repeat is on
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

// Forgets what the session was shown, once it closed
func (g *Guidance) Forget(session string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.shown, session)
}

// Counts the findings by what came of them
func (g *Guidance) Count(findings []Finding, outcome string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, f := range findings {
		g.tallies[[2]string{f.Name, outcome}]++
	}
}

// Matches since the process started
func (g *Guidance) Tallies() []Tally {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Tally, 0, len(g.tallies))
	for key, count := range g.tallies {
		out = append(out, Tally{Rule: key[0], Outcome: key[1], Count: count})
	}
	return out
}

// Names of every rule
func Names() []string {
	out := make([]string, len(Rules))
	for i, rule := range Rules {
		out[i] = rule.Name
	}
	return out
}

// The block of guidance handed with a result or a refusal, in alpha's words: the rules that matched, each reminder, and the advice
func Text(findings []Finding) string {
	names := make([]string, len(findings))
	for i, f := range findings {
		names[i] = f.Name
	}
	plural := "s"
	if len(findings) == 1 {
		plural = ""
	}
	lines := []string{"", "---", fmt.Sprintf("⚠️ Security guidance — %d pattern%s matched (%s)", len(findings), plural, strings.Join(names, ", ")), ""}
	for _, f := range findings {
		lines = append(lines, f.Reminder, "")
	}
	lines = append(lines, "Pattern matches can be false positives. If the construct is safe in this context, briefly document why in a code comment and "+
		"continue. Otherwise, fix the code before moving on.")
	return strings.Join(lines, "\n")
}
