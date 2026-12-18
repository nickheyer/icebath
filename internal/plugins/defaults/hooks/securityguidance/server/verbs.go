package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Command is the slash command name handled by Verbs.
const Command = "security-guidance"

// Verbs implements /security-guidance subcommands for slash commands, screens, and RPCs.
type Verbs struct {
	config   *config.Config
	guidance *guidance.Guidance
}

// From identifies the caller profile, read-only restrictions, and working folder for path resolution.
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

const guide = "/security-guidance: flag dangerous code when the agent writes it\n" +
	"\n" +
	"  status                  Show status and the response to dangerous code\n" +
	"  on, off                 Enable or disable for this profile\n" +
	"  mode <warn|first|block>  Warn, block the first matching write per file, or block every matching write\n" +
	"  rules                   List patterns, enabled status and match counts\n" +
	"  rule <name> <on|off>     Enable or disable a pattern\n" +
	"  scan <path>             Scan a local file for matching patterns\n" +
	"\n" +
	"Matches can be false positives. The agent must fix the code or explain why it is safe."

// modes maps response mode constants to status descriptions, built on first use.
var modes = sync.OnceValue(func() map[string]string {
	return map[string]string{guidance.Warn: "warns the agent and allows the write",
		guidance.First: "blocks the first matching write per file in a session, then allows retries",
		guidance.Block: "blocks every write that introduces a dangerous pattern"}
})

// Run parses and executes a /security-guidance command line.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return v.status(cfg), nil
	}
	verb := strings.ToLower(words[0].Text)
	rest := make([]string, 0, len(words)-1)
	for _, word := range words[1:] {
		rest = append(rest, word.Text)
	}
	reads := slices.Contains([]string{"status", "rules", "help", "-h", "--help", "?"}, verb)
	if from.Limited && !reads {
		return "", errors.New("Read-only access: /security-guidance " + verb + " modifies profile settings or reads local files, " +
			"which requires local owner access.")
	}
	// Disabling guidance, turning off a pattern, or weakening the action relaxes protections profile-wide, so guarded senders
	// are rejected (tools.GuardOf). Re-enabling protections is always permitted.
	if why := tools.GuardOf(ctx); why != "" && lowers(cfg, verb, rest) {
		return "", errors.New(why)
	}
	usage := func(text string) error { return slash.Wrong(Command, text, "Provide the required arguments.") }
	switch {
	case slash.Helping(verb):
		return guide, nil
	case verb == "status":
		return v.status(cfg), nil
	case verb == "on" || verb == "off":
		if err := cfg.Set(securityguidanceconfig.Enabled, verb == "on"); err != nil {
			return "", err
		}
		return "Security guidance is " + verb + " for this profile." + v.overridden(cfg), nil
	case verb == "mode":
		if len(rest) != 1 || modes()[strings.ToLower(rest[0])] == "" {
			return "", usage("mode <warn|first|block>")
		}
		mode := strings.ToLower(rest[0])
		if err := cfg.Set(securityguidanceconfig.Mode, mode); err != nil {
			return "", err
		}
		return "On dangerous writes, security guidance " + modes()[mode] + "." + v.overridden(cfg), nil
	case verb == "rules":
		return v.rules(cfg), nil
	case verb == "rule":
		if len(rest) != 2 || (rest[1] != "on" && rest[1] != "off") {
			return "", usage("rule <name> <on|off>")
		}
		if err := v.Rule(cfg, rest[0], rest[1] == "on"); err != nil {
			return "", err
		}
		return "Pattern " + rest[0] + " is now " + rest[1] + " for this profile.", nil
	case verb == "scan":
		if len(rest) == 0 {
			return "", usage("scan <path>")
		}
		path := fsx.ExpandHome(strings.Join(rest, " "))
		if !filepath.IsAbs(path) && from.Cwd != "" {
			path = filepath.Join(from.Cwd, path)
		}
		findings, err := v.Scan(cfg, path, "")
		if err != nil {
			return "", err
		}
		if len(findings) == 0 {
			return "No dangerous patterns found in " + path + ".", nil
		}
		return strings.TrimSpace(guidance.Text(findings)), nil
	}
	return "", fmt.Errorf("Unknown subcommand: %s. Use /security-guidance help to list commands.", strs.Typed(words[0].Text))
}

// strength ranks the response modes by how much of a dangerous write they stop: a lower rank stops less, built on first use.
var strength = sync.OnceValue(func() map[string]int {
	return map[string]int{guidance.Warn: 0, guidance.First: 1, guidance.Block: 2}
})

// lowers reports whether verb with the words after it turns guidance off, turns a pattern off, or answers dangerous writes with a mode
// that stops less than the profile's current one.
func lowers(cfg *config.Config, verb string, rest []string) bool {
	switch verb {
	case "off":
		return true
	case "rule":
		return len(rest) == 2 && rest[1] == "off"
	case "mode":
		mode := ""
		if len(rest) == 1 {
			mode = strings.ToLower(rest[0])
		}
		return modes()[mode] != "" && strength()[mode] < strength()[guidance.Mode(cfg)]
	}
	return false
}

// overridden describes active environment variable overrides, if any.
func (v *Verbs) overridden(cfg *config.Config) string {
	if over := guidance.Overrides(cfg); len(over) > 0 {
		return " Note: " + strs.And(over) + " in this profile's environment."
	}
	return ""
}

// status formats the current security guidance configuration and rule counts.
func (v *Verbs) status(cfg *config.Config) string {
	if !guidance.On(cfg) {
		return "Security guidance is off for this profile. Use /security-guidance on to enable warnings for dangerous code." +
			v.overridden(cfg)
	}
	mode := guidance.Mode(cfg)
	once := " Each pattern triggers once per file per session."
	if cfg.GetBool(securityguidanceconfig.Repeat) {
		once = " Each matching write triggers a warning."
	}
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	said := fmt.Sprintf("Security guidance is on: it %s.%s Enabled: %d of %s.", modes()[mode], once,
		len(guidance.Rules)-len(off)-len(v.guidance.Broken()), strs.Count(len(guidance.Rules), "pattern"))
	if len(off) > 0 {
		said += " Disabled: " + strings.Join(off, ", ") + "."
	}
	return said + v.overridden(cfg)
}

// rules lists all patterns with their enabled state and match counts.
func (v *Verbs) rules(cfg *config.Config) string {
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	counts := map[string]int{}
	for _, t := range v.guidance.Tallies() {
		counts[t.Rule] += t.Count
	}
	lines := []string{"Dangerous code patterns:"}
	for _, rule := range guidance.Rules {
		state := "on"
		switch {
		case v.guidance.Broken()[rule.Name] != "":
			state = "broken"
		case slices.Contains(off, rule.Name):
			state = "off"
		}
		line := fmt.Sprintf("  %-28s %-6s %s", rule.Name, state, rule.Title)
		if counts[rule.Name] > 0 {
			line += ", matched " + strs.Count(counts[rule.Name], "time")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Rule enables or disables a named pattern for cfg's profile.
func (v *Verbs) Rule(cfg *config.Config, name string, on bool) error {
	if !slices.Contains(guidance.Names(), name) {
		return fmt.Errorf("Unknown pattern %s. Run /security-guidance rules to list patterns.", strs.Typed(name))
	}
	off := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(securityguidanceconfig.RulesOff)), func(n string) bool { return n == name })
	if !on {
		off = append(off, name)
	}
	return cfg.Set(securityguidanceconfig.RulesOff, off)
}

// Scan checks text (or the file at path if text is empty) against enabled rules.
func (v *Verbs) Scan(cfg *config.Config, path, text string) ([]guidance.Finding, error) {
	if text == "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s cannot be read: %w", path, err)
		}
		if len(data) > cfg.GetInt(securityguidanceconfig.MaxSize) {
			return nil, fmt.Errorf("%s exceeds the scan size limit, so security guidance skipped it.", path)
		}
		text = string(data)
	}
	return v.guidance.Scan(cfg, path, text), nil
}
