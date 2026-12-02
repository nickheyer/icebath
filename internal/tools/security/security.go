package security

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	tools *tools.Tools
}

// What the agent's tools let out or run that they should not: keys left in what they show the model, folders so wide that the code
// checkers run the programs of any project in them, and tools that run code while a person turned the terminal off
func Register(host *security.Security, tl *tools.Tools) {
	host.Register(checks{tools: tl})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "tools.redact", Title: "Keys tools show the model", Run: redact},
		{Name: "tools.trusted", Title: "Folders trusted with code", Run: trusted},
		{Name: "tools.code", Title: "Tools that run code", Run: c.code},
	}
}

// Words of a tool's description that say it runs commands or code, such as "Execute a shell command" or "Runs Python code"
var running = regexp.MustCompile(`(?i)\b(run|runs|running|execute|executes|executing|evaluate|evaluates|evaluating)\s+(an?\s+|the\s+|any\s+|` +
	`arbitrary\s+)?(shell\s+|terminal\s+|system\s+|python\s+|javascript\s+|bash\s+|powershell\s+)?(commands?|code|scripts?)\b`)

// Words of a tool's name that say it runs commands or code, such as run_shell or exec
var runners = []string{"exec", "execute", "shell", "bash", "zsh", "sh", "powershell", "pwsh", "cmd", "terminal", "subprocess", "repl", "eval"}

// Whether the tool's name or description says it runs commands or code
func looksRunning(def tools.Def) bool {
	for _, word := range strings.FieldsFunc(strings.ToLower(def.Name), func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		if slices.Contains(runners, word) {
			return true
		}
	}
	description, _ := def.Schema["description"].(string)
	return running.MatchString(description)
}

// Tools that run code the agent writes while a person turned every tool that runs commands off: one that says it runs code is held back
// now and offered again unasked the moment the terminal is turned on, and one of an MCP server or an extension that looks like it runs
// commands and does not say so is offered as it is, so the agent runs commands through it with the terminal off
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
		finding := security.Finding{Key: name, Repairs: "Turns " + label + " off.", Repair: func(context.Context) (string, error) {
			turned, err := c.tools.Turn(cfg, []string{name}, false)
			return turned.Said, err
		}}
		switch {
		case def.Runs == tools.RunsCode:
			finding.Severity, finding.Title = security.Low, label+" is on while the "+why.Group+" is off"
			finding.About = "It runs code the agent writes, which is running commands by another name. icebath holds it back while the " +
				why.Group + " is off, and offers it again, without asking, the moment the " + why.Group + " is turned on."
			finding.Fix = "Turn " + label + " off in /tools as well, so it stays off whatever the " + why.Group + " does."
		case def.Runs == tools.RunsNothing && (def.MCP != "" || def.Profile != "") && looksRunning(def):
			source := "an extension"
			if def.MCP != "" {
				source = "the MCP server " + def.MCP
			}
			finding.Severity, finding.Title = security.Medium, label+" looks like it runs commands while the "+why.Group+" is off"
			finding.About = "It is a tool of " + source + ", and its name or description says it runs commands or code, yet " + source +
				" does not say so to icebath. So it is offered while the " + why.Group + " is off, and the agent can run commands through it."
			finding.Fix = "Turn " + label + " off in /tools while the " + why.Group + " is off, or have " + source + " say that it runs code, " +
				"so it goes with the " + why.Group + "."
		default:
			continue
		}
		out = append(out, finding)
	}
	return out, nil
}

// Whether keys in what the tools read, such as files and search results, go to the model as they are
func redact(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetBool(toolsconfig.RedactSecrets) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "Keys in what the tools read go to the model as they are",
		About: "Redact is off, so a key in a file, a command's output or a page the agent reads is sent to the provider of the model, kept " +
			"in the transcript and may be repeated in a reply or a chat.",
		Fix: "Turn Redact on in the settings of the tools."}
	_, setting, _ := cfg.Setting(toolsconfig.RedactSecrets)
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		finding.Fix = "Take " + variable + " out of the environment icebath starts in, or set it to true."
		return []security.Finding{finding}, nil
	}
	finding.Repairs = "Turns Redact on."
	finding.Repair = func(context.Context) (string, error) {
		if err := cfg.Set(toolsconfig.RedactSecrets, true); err != nil {
			return "", err
		}
		return "Redact is on.", nil
	}
	return []security.Finding{finding}, nil
}

// Whether a folder trusted with code is the home folder or a root, so the linters and code checkers run the programs of any project
// anywhere under it, one a download or a clone brought in too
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
	return []security.Finding{{Severity: security.Medium, Title: "Code checkers run the programs of every project in " + strings.Join(wide, ", "),
		About: "Trusted in the settings of the tools holds a folder as wide as your home folder or a whole drive, so the programs any " +
			"project there names, one you only downloaded too, run when the agent checks its code.",
		Fix:     "Trust the folders of your own projects one by one in Trusted.",
		Repairs: "Takes " + strings.Join(wide, ", ") + " out of Trusted.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(listed), func(folder string) bool { return slices.Contains(wide, folder) })
			if err := cfg.Set(toolsconfig.TrustedWorkspaces, kept); err != nil {
				return "", err
			}
			return "Trusted no longer holds " + strings.Join(wide, ", ") + ".", nil
		}}}, nil
}
