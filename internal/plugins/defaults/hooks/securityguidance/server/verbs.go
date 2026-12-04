package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Word of the slash command the verbs are typed after
const Command = "security-guidance"

// The words of /security-guidance as sessions, the screen and the Connect service run them, answered in text a person reads
type Verbs struct {
	config   *config.Config
	guidance *guidance.Guidance
}

// Who runs words of /security-guidance: the profile they act on, whether a chat app limits the person to some of its commands, who then
// reads alone, and the folder the session works in, which a path typed without its folder is read from
type From struct {
	Profile string
	Limited bool
	Cwd     string
}

const guide = "/security-guidance — flag dangerous code as the agent writes it\n" +
	"\n" +
	"  status                  Show status and the response to dangerous code\n" +
	"  on, off                 Enable or disable for this profile\n" +
	"  mode <warn|first|block>  Warn, block the first matching write per file, or block every matching write\n" +
	"  rules                   List patterns, enabled status and match counts\n" +
	"  rule <name> <on|off>     Enable or disable a pattern\n" +
	"  scan <path>             Scan a local file for matching patterns\n" +
	"\n" +
	"Matches can be false positives. The agent must fix the code or explain why it is safe."

// Words of each mode, as status says them
var modes = map[string]string{guidance.Warn: "warns the agent and allows the write",
	guidance.First: "blocks the first matching write per file in a session, then allows retries",
	guidance.Block: "blocks every write that introduces a dangerous pattern"}

// Runs the line for who typed it, status when it is empty; what it answered, or an error the person reads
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
		return "", errors.New("You may only read here: /security-guidance " + verb + " changes the settings of this profile or reads its files, " +
			"which its owner does.")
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
		if len(rest) != 1 || modes[strings.ToLower(rest[0])] == "" {
			return "", usage("mode <warn|first|block>")
		}
		mode := strings.ToLower(rest[0])
		if err := cfg.Set(securityguidanceconfig.Mode, mode); err != nil {
			return "", err
		}
		return "On dangerous writes, security guidance " + modes[mode] + "." + v.overridden(cfg), nil
	case verb == "rules":
		return v.rules(cfg), nil
	case verb == "rule":
		if len(rest) != 2 || (rest[1] != "on" && rest[1] != "off") {
			return "", usage("rule <name> <on|off>")
		}
		if err := v.Rule(cfg, rest[0], rest[1] == "on"); err != nil {
			return "", err
		}
		return "The pattern " + rest[0] + " is " + rest[1] + " for this profile.", nil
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
	return "", fmt.Errorf("Unknown command: %s. Use /security-guidance help to list commands.", strs.Typed(words[0].Text))
}

// What the variables of the environment change of what was just set, a sentence, empty when nothing
func (v *Verbs) overridden(cfg *config.Config) string {
	if over := guidance.Overrides(cfg); len(over) > 0 {
		return " But " + strs.And(over) + " in this profile's environment."
	}
	return ""
}

// Whether security guidance is on, what it does, the patterns left out and the variables that override the settings
func (v *Verbs) status(cfg *config.Config) string {
	if !guidance.On(cfg) {
		return "Security guidance is off for this profile. Use /security-guidance on to enable warnings about dangerous code." +
			v.overridden(cfg)
	}
	mode := guidance.Mode(cfg)
	once := " Each pattern triggers once per file per session."
	if cfg.GetBool(securityguidanceconfig.Repeat) {
		once = " Each matching write triggers a warning."
	}
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	said := fmt.Sprintf("Security guidance is on: it %s.%s Enabled: %d of %s.", modes[mode], once,
		len(guidance.Rules)-len(off)-len(v.guidance.Broken()), strs.Count(len(guidance.Rules), "pattern"))
	if len(off) > 0 {
		said += " Disabled: " + strings.Join(off, ", ") + "."
	}
	return said + v.overridden(cfg)
}

// Every pattern, whether it warns, and how often it matched since icebath started
func (v *Verbs) rules(cfg *config.Config) string {
	off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	counts := map[string]int{}
	for _, t := range v.guidance.Tallies() {
		counts[t.Rule] += t.Count
	}
	lines := []string{"Patterns of dangerous code:"}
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

// Turns one pattern on or off for the profile
func (v *Verbs) Rule(cfg *config.Config, name string, on bool) error {
	if !slices.Contains(guidance.Names(), name) {
		return fmt.Errorf("Security guidance has no pattern %s. /security-guidance rules lists them.", strs.Typed(name))
	}
	off := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(securityguidanceconfig.RulesOff)), func(n string) bool { return n == name })
	if !on {
		off = append(off, name)
	}
	return cfg.Set(securityguidanceconfig.RulesOff, off)
}

// The patterns a text written to the path holds, the file of this computer read when the text is empty
func (v *Verbs) Scan(cfg *config.Config, path, text string) ([]guidance.Finding, error) {
	if text == "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s can't be read: %w", path, err)
		}
		if len(data) > cfg.GetInt(securityguidanceconfig.MaxSize) {
			return nil, fmt.Errorf("%s is larger than Largest text checked, so security guidance does not look at it.", path)
		}
		text = string(data)
	}
	return v.guidance.Scan(cfg, path, text), nil
}
