package security

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/osv"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Advisories is the check name for known vulnerabilities and malware in installed packages.
const Advisories = "security.advisories"

// builtin returns Go standard library and module components embedded in icebath itself.
func builtin() []Component {
	source := "icebath itself"
	fix := "Update icebath with /update to a release built with a version that fixes it."
	var out []Component
	add := func(name, version string) {
		if version != "" {
			out = append(out, Component{Ecosystem: "Go", Name: name, Version: version, Source: source, Global: true, Fix: fix,
				Slash: "/update"})
		}
	}
	add("stdlib", toolchain(runtime.Version()))
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return out
	}
	add(info.Main.Path, module(info.Main.Version))
	for _, dep := range info.Deps {
		if dep.Replace != nil {
			dep = dep.Replace
		}
		add(dep.Path, module(dep.Version))
	}
	return out
}

// release matches Go toolchain release tags in OSV format (for example, go1.27rc1).
var release = lazyRegexp(`^go(\d+)\.(\d+)(?:\.(\d+))?(?:(rc|beta)(\d+))?$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// toolchain converts a Go toolchain version string to OSV semver format, or "" for dev builds.
func toolchain(version string) string {
	version, _, _ = strings.Cut(version, " ")
	m := release().FindStringSubmatch(version)
	if m == nil {
		return ""
	}
	patch := m[3]
	if patch == "" {
		patch = "0"
	}
	out := m[1] + "." + m[2] + "." + patch
	if m[4] != "" {
		out += "-" + m[4] + "." + m[5]
	}
	return out
}

// module converts a Go module version to OSV format by stripping its v prefix, returning "" for "(devel)".
func module(version string) string {
	if version == "" || version == "(devel)" {
		return ""
	}
	return strings.TrimPrefix(version, "v")
}

// asked groups a package component with all sources that include it.
type asked struct {
	component Component
	sources   []string
}

// advisories queries OSV for known vulnerabilities and malware across built-in and plugin components.
func (s *Security) advisories(ctx context.Context, cfg *config.Config) ([]Finding, error) {
	listed, err := s.Components(ctx, cfg)
	if err != nil {
		Looked(ctx, "Some packages could not be listed: "+strs.Full(err.Error()))
	}
	var packages []osv.Package
	var holding []*asked
	byPackage := map[osv.Package]*asked{}
	for _, c := range append(builtin(), listed...) {
		key := osv.Package{Ecosystem: c.Ecosystem, Name: c.Name, Version: c.Version}
		if key.Ecosystem == "" || key.Name == "" || key.Version == "" {
			continue
		}
		if h, ok := byPackage[key]; ok {
			if !slices.Contains(h.sources, c.Source) {
				h.sources = append(h.sources, c.Source)
			}
			h.component.Global = h.component.Global && c.Global
			continue
		}
		h := &asked{component: c, sources: []string{c.Source}}
		byPackage[key] = h
		packages, holding = append(packages, key), append(holding, h)
	}
	if len(packages) == 0 {
		Looked(ctx, "No packages found to query on OSV")
		return nil, nil
	}
	found, err := osv.Audit(ctx, cfg, packages)
	if err != nil {
		return nil, err
	}
	Looked(ctx, "Queried OSV for "+strs.Count(len(packages), "package"))
	var out []Finding
	for i, h := range holding {
		for _, advisory := range found[i] {
			out = append(out, flawed(h, advisory))
		}
	}
	return out, nil
}

// flawed returns a Finding for a package advisory, including fixed versions when known.
func flawed(h *asked, advisory osv.Advisory) Finding {
	c := h.component
	named := c.Name + " " + c.Version
	from := strs.And(h.sources)
	severity, ok := ParseSeverity(advisory.Severity)
	if !ok {
		severity = Unknown
	}
	finding := Finding{Key: c.Ecosystem + "/" + c.Name + "@" + c.Version + "/" + advisory.ID, Severity: severity, Repairs: c.Repairs,
		Repair: c.Repair}
	var about []string
	if advisory.Summary != "" {
		about = append(about, strs.Full(advisory.Summary))
	}
	about = append(about, fmt.Sprintf("This is the %s package %s, used by %s.", c.Ecosystem, named, from))
	if aliases := slices.DeleteFunc(slices.Clone(advisory.Aliases), func(a string) bool { return a == advisory.ID }); len(aliases) > 0 {
		about = append(about, "Also known as "+strs.And(aliases)+".")
	}
	about = append(about, "Details: "+osv.Page(advisory.ID)+".")
	if advisory.Malware {
		finding.Severity = Critical
		finding.Title = fmt.Sprintf("%s is known malware, %s", named, advisory.ID)
		finding.About = strings.Join(append([]string{"OSV lists this package as malware that steals credentials or compromises the host."},
			about...), " ")
		finding.Fix = "Remove it immediately, rotate all credentials and passwords on this machine, and check for unauthorized SSH " +
			"keys, scheduled tasks, and startup items."
		return finding
	}
	finding.Title = fmt.Sprintf("%s has a known vulnerability, %s", named, advisory.ID)
	finding.About = strings.Join(about, " ")
	finding.Slash, finding.Setting = c.Slash, c.Setting
	switch {
	case c.Fix != "":
		finding.Fix = strs.Full(c.Fix)
	case len(advisory.Fixed) > 0:
		finding.Fix = "Update it to " + strs.Or(advisory.Fixed) + " or later."
	default:
		finding.Fix = "No fixed version is available yet. Remove or replace it if the vulnerability affects your usage."
	}
	if c.Fix != "" && len(advisory.Fixed) > 0 {
		finding.Fix += " Fixed in " + strs.Or(advisory.Fixed) + "."
	}
	return finding
}
