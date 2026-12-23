package security

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	tools *tools.Tools
}

// Register registers security checks for tool output redaction, trusted workspaces, and code execution.
func Register(host *security.Security, tl *tools.Tools) {
	host.Register(checks{tools: tl})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "tools.redact", Title: "Secrets in tool output", Run: redact},
		{Name: "tools.phones", Title: "Phone numbers in replies", Run: phones},
		{Name: "tools.trusted", Title: "Trusted workspace folders", Run: trusted},
		{Name: "tools.code", Title: "Code-execution tools", Run: c.code},
	}
}

// Matches tool descriptions that describe running shell commands or code.
var running = lazyRegexp(`(?i)\b(run|runs|running|execute|executes|executing|evaluate|evaluates|evaluating)\s+(an?\s+|the\s+|any\s+|` +
	`arbitrary\s+)?(shell\s+|terminal\s+|system\s+|python\s+|javascript\s+|bash\s+|powershell\s+)?(commands?|code|scripts?)\b`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Tool name tokens that indicate command or code execution.
var runners = []string{"exec", "execute", "shell", "bash", "zsh", "sh", "powershell", "pwsh", "cmd", "terminal", "subprocess", "repl", "eval"}

// looksRunning reports whether def's name or description indicates command or code execution.
func looksRunning(def tools.Def) bool {
	for _, word := range strings.FieldsFunc(strings.ToLower(def.Name), func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		if slices.Contains(runners, word) {
			return true
		}
	}
	description, _ := def.Schema["description"].(string)
	return running().MatchString(description)
}

// code flags tools that execute code while command-execution tools are disabled.
func (c checks) code(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	why, shut := c.tools.Unrun(cfg)
	if !shut || !why.Off {
		return nil, nil
	}
	off := cfg.GetStringSlice(toolsconfig.Disabled)
	var out []security.Finding
	for _, def := range c.tools.Of(cfg) {
		if slices.Contains(off, def.Name) {
			continue
		}
		label, name := def.Label(), def.Name
		finding := security.Finding{Key: name, Repairs: "Disables " + label + ".", Repair: func(context.Context) (string, error) {
			turned, err := c.tools.Turn(cfg, []string{name}, false)
			return turned.Said, err
		}}
		switch {
		case def.Runs == tools.RunsCode:
			finding.Severity, finding.Title = security.Low, label+" is enabled while "+why.Group+" is off"
			finding.About = "This tool runs agent-written code, which is equivalent to running commands. icebath hides it while " +
				why.Group + " is off, and re-enables it automatically if " + why.Group + " is turned on."
			finding.Fix = "Disable " + label + " in /tools so it stays off regardless of " + why.Group + " status."
		case def.Runs == tools.RunsNothing && (def.MCP != "" || def.Profile != "") && looksRunning(def):
			source := "an extension"
			if def.MCP != "" {
				source = "the MCP server " + def.MCP
			}
			finding.Severity, finding.Title = security.Medium, label+" appears to run commands while "+why.Group+" is off"
			finding.About = "This tool from " + source + " has a name or description indicating command or code execution, without " +
				"declaring that capability to icebath. It remains available while " + why.Group + " is off."
			finding.Fix = "Disable " + label + " in /tools while " + why.Group + " is off, or mark it as code-executing in " + source + "."
		default:
			continue
		}
		out = append(out, finding)
	}
	return out, nil
}

// redact reports when secret redaction in tool output is disabled.
func redact(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetBool(toolsconfig.RedactSecrets) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "Secrets in tool output are sent unmasked",
		About: "Redact is off, so secrets in files, command output, or web pages are sent to the model provider, saved " +
			"in transcripts, and may appear in replies.",
		Fix: "Enable Redact in tool settings."}
	_, setting, _ := cfg.Setting(toolsconfig.RedactSecrets)
	switch source, variable := cfg.Source(setting); source {
	case config.FromManaged:
		finding.Fix = cfg.Pinner() + " disabled Redact for this machine. Ask an administrator to enable it."
		return []security.Finding{finding}, nil
	case config.FromEnvironment:
		finding.Fix = "Unset " + variable + " in the environment or set it to true."
		return []security.Finding{finding}, nil
	}
	finding.Repairs = "Enables Redact."
	finding.Repair = func(context.Context) (string, error) {
		if err := cfg.Set(toolsconfig.RedactSecrets, true); err != nil {
			return "", err
		}
		return "Redact enabled.", nil
	}
	return []security.Finding{finding}, nil
}

// phones reports when phone-number redaction in model replies is disabled.
func phones(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetBool(toolsconfig.RedactPhones) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Low, Title: "Phone numbers in replies are sent unmasked",
		About: "Phone number redaction is off, so phone numbers in agent replies are stored in transcripts and sent to " +
			"chat apps unmasked. Other secrets remain masked.",
		Fix: "Enable Phone numbers in tool settings."}
	_, setting, _ := cfg.Setting(toolsconfig.RedactPhones)
	if source, _ := cfg.Source(setting); source == config.FromManaged {
		finding.Fix = cfg.Pinner() + " disabled Phone numbers for this machine. Ask an administrator to enable it."
		return []security.Finding{finding}, nil
	}
	finding.Repairs = "Enables Phone numbers."
	finding.Repair = func(context.Context) (string, error) {
		if err := cfg.Set(toolsconfig.RedactPhones, true); err != nil {
			return "", err
		}
		return "Phone numbers in replies and chat messages are masked.", nil
	}
	return []security.Finding{finding}, nil
}

// trusted flags overly broad workspace paths (such as home or root directories) that allow code checkers to execute project hooks.
func trusted(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listed := cfg.GetStringSlice(toolsconfig.TrustedWorkspaces)
	home, _ := os.UserHomeDir()
	var wide []string
	for _, folder := range listed {
		path := fsx.Written(strings.TrimSpace(folder))
		if path == "" {
			continue
		}
		if filepath.Dir(path) == path || home != "" && fsx.Resolved(home) == path || home != "" && fsx.Within(fsx.Resolved(home), path) {
			wide = append(wide, folder)
		}
	}
	if len(wide) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Code checkers can execute project tools in " + strings.Join(wide, ", "),
		About: "Trusted workspaces include a broad directory such as your home folder or drive root, allowing configured tools from " +
			"any project inside it to run during code checks.",
		Fix:     "Add individual project folders to Trusted instead.",
		Repairs: "Removes " + strings.Join(wide, ", ") + " from Trusted.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(listed), func(folder string) bool { return slices.Contains(wide, folder) })
			if err := cfg.Set(toolsconfig.TrustedWorkspaces, kept); err != nil {
				return "", err
			}
			return "Removed " + strings.Join(wide, ", ") + " from Trusted.", nil
		}}}, nil
}
