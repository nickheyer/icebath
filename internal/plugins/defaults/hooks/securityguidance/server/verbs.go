package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Command is the slash command name handled by Verbs.
const Command = "security-guidance"

// Usage is what /security-guidance takes after its name.
const Usage = "[@profile] [status | on | off | mode <warn|first|block> | rules | rule <name> <on|off> | scan <path> | help]"

// Verbs implements the /security-guidance verbs for slash commands and RPCs.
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
	"  status                   Show status and the response to dangerous code\n" +
	"  on, off                  Enable or disable for this profile\n" +
	"  mode <warn|first|block>  Warn, block the first matching write per file, or block every matching write\n" +
	"  rules                    List patterns, enabled status and match counts\n" +
	"  rule <name> <on|off>     Enable or disable a pattern\n" +
	"  scan <path>              Scan a file on the server's computer for matching patterns\n" +
	"\n" +
	"Start with @profile to act on another profile. Matches can be false positives. The agent must fix the code or explain why it is safe."

// modes maps response mode constants to status descriptions, built on first use.
var modes = sync.OnceValue(func() map[string]string {
	return map[string]string{guidance.Warn: "warns the agent and allows the write",
		guidance.First: "blocks the first matching write per file in a session, then allows retries",
		guidance.Block: "blocks every write that introduces a dangerous pattern"}
})

// invalid marks an error about the request itself rather than about the state of the profile or the server's computer.
type invalid struct{ error }

// Run parses and executes the words after /security-guidance. Words that start with "@profile" act on that profile.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	cfg, err := v.config.Of(from.Profile)
	if err != nil {
		return "", err
	}
	if named, rest := profile.Split(line); named != "" {
		if cfg, err = views.Profile(ctx, v.config, named); err != nil {
			return "", err
		}
		line = rest
	}
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return v.said(cfg, v.guidance.Standings(cfg)), nil
	}
	verb := strings.ToLower(words[0].Text)
	rest := make([]string, 0, len(words)-1)
	for _, word := range words[1:] {
		rest = append(rest, word.Text)
	}
	reads := verb == "status" || verb == "rules" || slash.Helping(verb)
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
		return v.said(cfg, v.guidance.Standings(cfg)), nil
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
		if len(rest) != 2 || !switched(rest[1]) {
			return "", usage("rule <name> <on|off>")
		}
		_, said, err := v.Rule(cfg, rest[0], strings.EqualFold(rest[1], "on"))
		return said, err
	case verb == "scan":
		if len(rest) == 0 {
			return "", usage("scan <path>")
		}
		scanned, err := v.Scan(cfg, strings.Join(rest, " "), "", from.Cwd)
		if err != nil {
			return "", err
		}
		if len(scanned.Findings) == 0 {
			return scanned.Said, nil
		}
		return strings.TrimSpace(guidance.Text(scanned.Findings)), nil
	}
	return "", slash.Wrong(Command, Usage, fmt.Sprintf("Unknown /security-guidance command %s. Run /security-guidance help for a list.",
		strs.Typed(words[0].Text)))
}

// switched reports whether word is "on" or "off" in any letter case.
func switched(word string) bool {
	return strings.EqualFold(word, "on") || strings.EqualFold(word, "off")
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
		return len(rest) == 2 && strings.EqualFold(rest[1], "off")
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

// said formats the security guidance settings and pattern counts for cfg's profile, given what each pattern does there in standings.
func (v *Verbs) said(cfg *config.Config, standings []guidance.Standing) string {
	if !guidance.On(cfg) {
		return "Security guidance is off for this profile. Use /security-guidance on to enable warnings for dangerous code." +
			v.overridden(cfg)
	}
	once := " Each pattern triggers once per file per session."
	if cfg.GetBool(securityguidanceconfig.Repeat) {
		once = " Each matching write triggers a warning."
	}
	active, off := guidance.Counted(standings)
	said := fmt.Sprintf("Security guidance is on: it %s.%s %d of %s check writes.", modes()[guidance.Mode(cfg)], once, active,
		strs.Count(len(standings), "pattern"))
	if len(off) > 0 {
		said += " Disabled: " + strings.Join(off, ", ") + "."
	}
	var broken []string
	for _, s := range standings {
		if s.Broken != "" {
			broken = append(broken, s.Name)
		}
	}
	if len(broken) > 0 {
		said += " Failed to compile: " + strings.Join(broken, ", ") + "."
	}
	return said + v.overridden(cfg)
}

// rules lists all patterns with their enabled state and match counts.
func (v *Verbs) rules(cfg *config.Config) string {
	lines := []string{"Dangerous code patterns:"}
	for _, s := range v.guidance.Standings(cfg) {
		state := "on"
		switch {
		case s.Broken != "":
			state = "broken"
		case !s.On:
			state = "off"
		}
		line := fmt.Sprintf("  %-28s %-6s %s", s.Name, state, s.Title)
		if matched := s.Warned + s.Refused; matched > 0 {
			line += ", matched " + strs.Count(matched, "time")
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Rule switches the pattern named name on or off for cfg's profile, matching the name without regard to letter case, and returns the
// pattern after the change with a sentence about the change.
func (v *Verbs) Rule(cfg *config.Config, name string, on bool) (guidance.Standing, string, error) {
	rule, ok := guidance.Find(name)
	if !ok {
		return guidance.Standing{}, "", invalid{fmt.Errorf("Unknown pattern %s. Run /security-guidance rules to list patterns.",
			strs.Typed(name))}
	}
	off := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(securityguidanceconfig.RulesOff)), func(n string) bool {
		return strings.EqualFold(n, rule.Name)
	})
	if !on {
		off = append(off, rule.Name)
	}
	if err := cfg.Set(securityguidanceconfig.RulesOff, off); err != nil {
		return guidance.Standing{}, "", err
	}
	standing, _ := v.guidance.Standing(cfg, rule.Name)
	word := "off"
	if on {
		word = "on"
	}
	said := rule.Title + " is " + word + " for this profile."
	switch {
	case on && standing.Broken != "":
		said += " Its pattern failed to compile, so it checks nothing until icebath is updated."
	case on && !guidance.On(cfg):
		said += " Security guidance itself is off, so no pattern checks writes. Turn it on with /security-guidance on."
	}
	return standing, said, nil
}

// Scanned is what a scan found.
type Scanned struct {
	// The scanned path, made absolute when the file was read. It is empty when a text was scanned with no path.
	Path string
	// Every enabled pattern that matched, in the order of the built-in patterns.
	Findings []guidance.Finding
	// Sentence about the scan: which patterns matched, or that none did.
	Said string
}

// Scan checks text, or the file at path when text is empty, against the patterns cfg's profile has on. A relative path is taken from
// cwd, and a relative path to read with no cwd is refused.
func (v *Verbs) Scan(cfg *config.Config, path, text, cwd string) (Scanned, error) {
	if path = strings.TrimSpace(path); path != "" {
		path = fsx.ExpandHome(path)
		if !filepath.IsAbs(path) && strings.TrimSpace(cwd) != "" {
			path = filepath.Join(fsx.ExpandHome(strings.TrimSpace(cwd)), path)
		}
		path = filepath.Clean(path)
	}
	limit := cfg.GetInt(securityguidanceconfig.MaxSize)
	switch {
	case text != "" && len(text) > limit:
		return Scanned{}, invalid{errors.New("The text exceeds the scan size limit, so security guidance skipped it.")}
	case text != "":
	case path == "":
		return Scanned{}, invalid{errors.New("Give a file path or a text to scan.")}
	case !filepath.IsAbs(path):
		return Scanned{}, invalid{fmt.Errorf("%s is a relative path. Give the file's full path on the server's computer, "+
			"or a folder to resolve it against.", path)}
	default:
		read, err := content(path, limit)
		if err != nil {
			return Scanned{}, err
		}
		text = read
	}
	findings := v.guidance.Scan(cfg, path, text)
	return Scanned{Path: path, Findings: findings, Said: scanned(path, findings)}, nil
}

// content returns the text in the file at path, refusing a file that is missing, unreadable, not a regular file or larger than limit
// with a sentence that says which.
func content(path string, limit int) (string, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("%s does not exist on the server's computer.", path)
	case errors.Is(err, fs.ErrPermission):
		return "", fmt.Errorf("icebath may not read %s. Check the file's permissions.", path)
	case err != nil:
		return "", fmt.Errorf("%s cannot be read: %s", path, strs.Sentence(err.Error()))
	case info.IsDir():
		return "", invalid{fmt.Errorf("%s is a folder. Give the path to a file in it.", path)}
	case !info.Mode().IsRegular():
		return "", invalid{fmt.Errorf("%s is not a regular file, so security guidance does not scan it.", path)}
	case info.Size() > int64(limit):
		return "", fmt.Errorf("%s exceeds the scan size limit, so security guidance skipped it.", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s cannot be read: %s", path, strs.Sentence(err.Error()))
	}
	return string(data), nil
}

// scanned is the sentence about a scan of path that found findings. An empty path is a text with no path.
func scanned(path string, findings []guidance.Finding) string {
	where := path
	if where == "" {
		where = "the text"
	}
	if len(findings) == 0 {
		return "No dangerous code patterns matched " + where + "."
	}
	titles := make([]string, len(findings))
	for i, f := range findings {
		titles[i] = f.Name
		if rule, ok := guidance.Find(f.Name); ok {
			titles[i] = rule.Title
		}
	}
	return strs.Count(len(findings), "dangerous code pattern") + " matched " + where + ": " + strs.And(titles) + "."
}

// Values completes the pattern names /security-guidance rule takes.
func (v *Verbs) Values(_ context.Context, ask slash.Ask) []slash.Value {
	if !strings.EqualFold(ask.Hole, "name") {
		return nil
	}
	out := make([]slash.Value, len(guidance.Rules))
	for i, rule := range guidance.Rules {
		out[i] = slash.Value{Text: rule.Name, About: rule.Title}
	}
	return out
}
