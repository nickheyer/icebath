package security

import (
	"bytes"
	"cmp"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	extensions *extensions.Extensions
	skills     *skills.Registry
}

// What makes the extensions of a profile unsafe: code the scan of installs calls dangerous, files changed since they were installed and
// installs nothing scans; and the packages they are built of, which the audit asks OSV about
func Register(host *security.Security, installed *extensions.Extensions, guard *skills.Registry) {
	host.Register(checks{extensions: installed, skills: guard})
	host.Register(projects{extensions: installed})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "extensions.code", Title: "Code of the extensions", Run: c.code},
		{Name: "extensions.scan", Title: "Scans of new extensions", Run: scan},
		{Name: "extensions.trust", Title: "Extensions you trust with more", Run: c.trust},
	}
}

// Every extension that is on and whose manifest grants it a kind of trust, such as being the agent's memory or a model provider, or a
// request of trust, such as questions to the person: what it may do as one, held more lightly for one the catalog lists as official or
// verified than for one of any other source
func (c checks) trust(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, e := range c.extensions.Installed(cfg) {
		if !e.On || e.Manifest == nil {
			continue
		}
		for _, kind := range c.extensions.Trusted(e.Manifest) {
			finding := security.Finding{Key: e.Name + "/" + kind.Grant, Severity: security.Medium,
				Title: "The extension " + e.Title() + " is trusted as " + article(kind.Noun) + " " + kind.Noun,
				About: strs.Full(kind.Trust) + " It came from " + strs.Filled(e.Record.URL, e.Record.Entry, "a folder of this computer") + ", which " +
					"no review of icebath's catalog vouches for, so whoever wrote it reads and does all of that.",
				Fix:     "Remove the extension in /extensions unless you trust who wrote it, or dismiss this once you do.",
				Repairs: "Turns the extension " + e.Title() + " off.", Repair: off(cfg, c.extensions, e.Name)}
			if e.Vetted() {
				finding.Severity = security.Low
				finding.About = strs.Full(kind.Trust) + " The catalog lists it as " + e.Record.Tier + ", so its code was reviewed at " +
					"the commit installed."
			}
			out = append(out, finding)
		}
		out = append(out, c.requests(cfg, e)...)
	}
	return out, nil
}

// What the extension is granted to ask of icebath that reaches far: each request of trust its manifest grants, a strong right such as
// putting messages into chats held as high, each a step lower for one the catalog lists as official or verified
func (c checks) requests(cfg *config.Config, e *extensions.Extension) []security.Finding {
	var out []security.Finding
	for _, answer := range c.extensions.Granted(e.Manifest) {
		finding := security.Finding{Key: e.Name + "/requests/" + answer.Grant, Severity: security.Medium,
			Title: "The extension " + e.Title() + " may ask icebath for " + answer.Noun,
			About: strs.Full(answer.Trust) + " It came from " + strs.Filled(e.Record.URL, e.Record.Entry, "a folder of this computer") + ", which " +
				"no review of icebath's catalog vouches for, so whoever wrote it can do all of that.",
			Fix:     "Remove the extension in /extensions unless you trust who wrote it, or dismiss this once you do.",
			Repairs: "Turns the extension " + e.Title() + " off.", Repair: off(cfg, c.extensions, e.Name)}
		if answer.Strong {
			finding.Severity = security.High
			finding.About += " What it does there counts as done by you."
		}
		if e.Vetted() {
			finding.Severity--
			finding.About = strs.Full(answer.Trust) + " The catalog lists it as " + e.Record.Tier + ", so its code was reviewed at the commit " +
				"installed."
		}
		out = append(out, finding)
	}
	return out
}

// Turns the extension off, its files kept for the person to look at
func off(cfg *config.Config, host *extensions.Extensions, name string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := host.Turn(cfg, name, false); err != nil {
			return "", err
		}
		return "The extension " + name + " is off. Remove it in /extensions unless you trust where it came from.", nil
	}
}

// The article a noun takes
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(strings.ToLower(noun)[0])) {
		return "an"
	}
	return "a"
}

// Every extension that is on, scanned again with the guard installs are scanned with and checked against the files it was installed with:
// code the scan calls dangerous runs as the person, and files changed since the install are not what the person agreed to
func (c checks) code(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	installed := c.extensions.Installed(cfg)
	scanned := 0
	for _, e := range installed {
		if !e.On {
			continue
		}
		title := e.Title()
		if same, why, err := c.extensions.Check(cfg, e.Name); err == nil && !same && why != "" && e.Record.Digest != "" {
			out = append(out, security.Finding{Key: e.Name + "/changed", Severity: security.High,
				Title:   "The files of the extension " + title + " changed since it was installed",
				About:   strs.Full(why) + " Code it runs now is not the code you agreed to, and something on this computer changed it.",
				Fix:     "Install the extension again from where it came from in /extensions, or remove it.",
				Repairs: "Turns the extension " + title + " off.", Repair: off(cfg, c.extensions, e.Name)})
		}
		trust := "community"
		if e.Record.Entry != "" {
			trust = "trusted"
		}
		verdict, ran, err := c.skills.Scan(ctx, cfg, e.Dir, trust)
		if err != nil || !ran {
			continue
		}
		scanned++
		if verdict.Level != "dangerous" && verdict.Allowed {
			continue
		}
		out = append(out, security.Finding{Key: e.Name + "/scan", Severity: security.High,
			Title:   "The scan calls the code of the extension " + title + " dangerous",
			About:   strs.Full(cmp.Or(verdict.Reason, "The scan found what installs are refused for.")) + " " + verdict.Report,
			Fix:     "Remove the extension in /extensions unless you read its code and trust it.",
			Repairs: "Turns the extension " + title + " off.", Repair: off(cfg, c.extensions, e.Name)})
	}
	if scanned > 0 {
		security.Looked(ctx, "Scanned "+strs.Count(scanned, "extension"))
	}
	return out, nil
}

// The packages the extensions that are on are built of or pin: the Go modules a go.mod requires, the exact Python pins of a requirements
// file or a pyproject.toml, and the Node packages of a lock, each with the extension that has it
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	var out []security.Component
	for _, e := range c.extensions.Installed(cfg) {
		if !e.On {
			continue
		}
		source := "the extension " + e.Title()
		add := func(ecosystem string, found [][2]string) {
			for _, pin := range found {
				out = append(out, security.Component{Ecosystem: ecosystem, Name: pin[0], Version: pin[1], Source: source,
					Fix: "Update the extension " + e.Title() + " in /extensions once it moves to a version that fixes it."})
			}
		}
		add("Go", modules(filepath.Join(e.Dir, "go.mod")))
		for _, name := range []string{"requirements.txt", "requirements-dev.txt", "pyproject.toml"} {
			add("PyPI", pins(filepath.Join(e.Dir, name)))
		}
		add("npm", packages.NodeModules(e.Dir))
	}
	return out, nil
}

// A requirement of a go.mod, alone on its line or inside a require block
var required = regexp.MustCompile(`^\s*(?:require\s+)?([A-Za-z0-9][^\s]*)\s+(v[0-9][^\s]*)`)

// Every module the go.mod requires with its version as OSV writes it, those it replaces with a path of this computer left out
func modules(path string) [][2]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out [][2]string
	block := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "require ("):
			block = true
			continue
		case block && trimmed == ")":
			block = false
			continue
		case !block && !strings.HasPrefix(trimmed, "require "):
			continue
		}
		if m := required.FindStringSubmatch(trimmed); m != nil {
			out = append(out, [2]string{m[1], strings.TrimPrefix(m[2], "v")})
		}
	}
	return out
}

// An exact pin of a Python requirement, its extras and its marker aside, as alpha's audit reads the pins of plugins
var pinned = regexp.MustCompile(`^\s*"?([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]+\])?\s*==\s*([A-Za-z0-9._+!-]+)\s*(?:;[^"]*)?"?,?\s*$`)

// Every exact pin of a requirements file, or of the dependency lists of a pyproject.toml, comments and options left out
func pins(path string) [][2]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out [][2]string
	for _, line := range strings.Split(string(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
			continue
		}
		if m := pinned.FindStringSubmatch(line); m != nil {
			out = append(out, [2]string{m[1], m[2]})
		}
	}
	return out
}

// Whether extensions are installed with nothing scanning their code first
func scan(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetBool(extensionsconfig.Scan) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Extensions are installed without a scan of their code",
		About: "Scan of the extensions is off, so an extension that steals keys or runs commands as you is installed with nothing to warn " +
			"you.",
		Fix:     "Turn Scan on in the advanced settings of /extensions.",
		Repairs: "Turns Scan on.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(extensionsconfig.Scan, true); err != nil {
				return "", err
			}
			return "Extensions are scanned as they are installed and updated now.", nil
		}}}, nil
}
