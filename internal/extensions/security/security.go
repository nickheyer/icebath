package security

import (
	"bytes"
	"cmp"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	extensions *extensions.Extensions
	skills     *skills.Registry
}

// Register adds extension security checks (code scans, trust grants, and project extensions) to the security registry.
func Register(host *security.Security, installed *extensions.Extensions, guard *skills.Registry) {
	host.Register(checks{extensions: installed, skills: guard})
	host.Register(projects{extensions: installed})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "extensions.code", Title: "Extension code", Run: c.code},
		{Name: "extensions.scan", Title: "New extension scans", Run: scan},
		{Name: "extensions.trust", Title: "Trusted extensions", Run: c.trust},
	}
}

// trust reports enabled extensions with elevated trust grants (e.g., memory or model providers), with lower severity for catalog-vetted entries.
func (c checks) trust(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, e := range c.extensions.Installed(cfg) {
		if !e.On || e.Manifest == nil {
			continue
		}
		for _, kind := range c.extensions.Trusted(e.Manifest) {
			finding := security.Finding{Key: e.Name + "/" + kind.Grant, Severity: security.Medium,
				Title: "Extension " + e.Title() + " is trusted as " + article(kind.Noun) + " " + kind.Noun,
				About: strs.Full(kind.Trust) + " Installed from " + strs.Filled(e.Record.URL, e.Record.Entry, "a local directory") +
					" without catalog review, so its author has the same access.",
				Fix:     "Remove the extension with /extensions remove " + e.Name + " unless you trust the author, or dismiss this finding.",
				Repairs: "Disables extension " + e.Title() + ".", Repair: off(cfg, c.extensions, e.Name)}
			if e.Vetted() {
				finding.Severity = security.Low
				finding.About = strs.Full(kind.Trust) + " Listed in the catalog as " + e.Record.Tier + ", so its code was reviewed at the installed commit."
			}
			out = append(out, finding)
		}
		out = append(out, c.requests(cfg, e)...)
	}
	return out, nil
}

// requests reports elevated permissions granted in the extension manifest, with higher severity for powerful grants and lower severity for catalog-vetted entries.
func (c checks) requests(cfg *config.Config, e *extensions.Extension) []security.Finding {
	var out []security.Finding
	for _, answer := range c.extensions.Granted(e.Manifest) {
		finding := security.Finding{Key: e.Name + "/requests/" + answer.Grant, Severity: security.Medium,
			Title: "Extension " + e.Title() + " can request " + answer.Noun,
			About: strs.Full(answer.Trust) + " Installed from " + strs.Filled(e.Record.URL, e.Record.Entry, "a local directory") +
				" without catalog review, so its author has the same access.",
			Fix:     "Remove the extension with /extensions remove " + e.Name + " unless you trust the author, or dismiss this finding.",
			Repairs: "Disables extension " + e.Title() + ".", Repair: off(cfg, c.extensions, e.Name)}
		if answer.Strong {
			finding.Severity = security.High
			finding.About += " Actions it performs there run with your permissions."
		}
		if e.Vetted() {
			finding.Severity--
			finding.About = strs.Full(answer.Trust) + " Listed in the catalog as " + e.Record.Tier + ", so its code was reviewed at the installed commit."
		}
		out = append(out, finding)
	}
	return out
}

// off disables an extension while leaving its files on disk for inspection.
func off(cfg *config.Config, host *extensions.Extensions, name string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := host.Turn(cfg, name, false); err != nil {
			return "", err
		}
		return "Disabled extension " + name + ". Remove it with /extensions remove " + name + " unless you trust its source.", nil
	}
}

// article returns the indefinite article ("a" or "an") for noun.
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(strings.ToLower(noun)[0])) {
		return "an"
	}
	return "a"
}

// code verifies installed extension files against their install digest and re-scans enabled extensions for dangerous code.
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
				Title: "Extension " + title + " has modified files since install",
				About: strs.Full(why) + " Its current code differs from the version you approved and was modified locally.",
				Fix: "Install it again from its original source with /extensions update " + e.Name + ", or remove it with /extensions remove " +
					e.Name + ".",
				Repairs: "Disables extension " + title + ".", Repair: off(cfg, c.extensions, e.Name)})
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
			Title:   "Security scan flagged extension " + title + " as dangerous",
			About:   strs.Full(cmp.Or(verdict.Reason, "The scan detected dangerous code.")) + " " + verdict.Report,
			Fix:     "Remove the extension with /extensions remove " + e.Name + " unless you have reviewed and trust its code.",
			Repairs: "Disables extension " + title + ".", Repair: off(cfg, c.extensions, e.Name)})
	}
	if scanned > 0 {
		security.Looked(ctx, "Scanned "+strs.Count(scanned, "extension"))
	}
	return out, nil
}

// Components extracts Go, PyPI, and npm dependencies from enabled extensions for vulnerability auditing.
func (c checks) Components(_ context.Context, cfg *config.Config) ([]security.Component, error) {
	var out []security.Component
	for _, e := range c.extensions.Installed(cfg) {
		if !e.On {
			continue
		}
		source := "extension " + e.Title()
		add := func(ecosystem string, found [][2]string) {
			for _, pin := range found {
				out = append(out, security.Component{Ecosystem: ecosystem, Name: pin[0], Version: pin[1], Source: source,
					Fix: "Update extension " + e.Title() + " with /extensions update " + e.Name + " when a fixed version is released."})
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

// Matches a Go module requirement line, standalone or inside a require block.
var required = lazyRegexp(`^\s*(?:require\s+)?([A-Za-z0-9][^\s]*)\s+(v[0-9][^\s]*)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// modules parses Go module versions from go.mod for OSV auditing, ignoring local replace directives.
func modules(path string) [][2]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out [][2]string
	block := false
	requirePattern := required()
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
		if m := requirePattern.FindStringSubmatch(trimmed); m != nil {
			out = append(out, [2]string{m[1], strings.TrimPrefix(m[2], "v")})
		}
	}
	return out
}

// Matches an exact Python package pin (ignoring extras and environment markers).
var pinned = lazyRegexp(`^\s*"?([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]+\])?\s*==\s*([A-Za-z0-9._+!-]+)\s*(?:;[^"]*)?"?,?\s*$`)

// pins extracts exact package==version pins from a requirements file or pyproject.toml, skipping comments and options.
func pins(path string) [][2]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out [][2]string
	pinPattern := pinned()
	for _, line := range strings.Split(string(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
			continue
		}
		if m := pinPattern.FindStringSubmatch(line); m != nil {
			out = append(out, [2]string{m[1], m[2]})
		}
	}
	return out
}

// scan reports a medium-severity finding when extension install scanning is disabled.
func scan(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if cfg.GetBool(extensionsconfig.Scan) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Extension install scanning is disabled",
		About:   "Install scanning is off, so malicious extensions will not be flagged before installation.",
		Fix:     "Turn scanning on with /settings " + extensionsconfig.Scan + ".",
		Repairs: "Enables extension install scanning.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(extensionsconfig.Scan, true); err != nil {
				return "", err
			}
			return "Extension install scanning is now enabled.", nil
		}}}, nil
}
