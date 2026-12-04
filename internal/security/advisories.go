package security

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/osv"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the check of the known flaws and malware of every package the installation runs
const Advisories = "security.advisories"

// What icebath itself is built of, as the program knows it: the Go standard library of its toolchain, its own module when it is a release,
// and every module it was built with, the replacement of one that was replaced
func builtin() []Component {
	source := "icebath itself"
	fix := "Update icebath to a release built with a version that fixes it."
	var out []Component
	add := func(name, version string) {
		if version != "" {
			out = append(out, Component{Ecosystem: "Go", Name: name, Version: version, Source: source, Global: true, Fix: fix})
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

// A release of the Go toolchain, such as go1.27rc1, as OSV writes the versions of the standard library
var release = regexp.MustCompile(`^go(\d+)\.(\d+)(?:\.(\d+))?(?:(rc|beta)(\d+))?$`)

// Version of the standard library of the toolchain as OSV writes it, such as 1.27.0 or 1.27.0-rc.1; empty for a toolchain built from
// source, which no advisory names
func toolchain(version string) string {
	version, _, _ = strings.Cut(version, " ")
	m := release.FindStringSubmatch(version)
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

// Version of a module as OSV writes it, without its v. Empty for one built from a checkout, which no advisory names
func module(version string) string {
	if version == "" || version == "(devel)" {
		return ""
	}
	return strings.TrimPrefix(version, "v")
}

// One package and every source that has it
type asked struct {
	component Component
	sources   []string
}

// The known flaws and malware of every package the installation runs, as OSV knows them: icebath's own and those every feature brings.
// Malware is critical whatever its record says. A flaw is as serious as its record grades it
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
		Looked(ctx, "Nothing was found to ask OSV about")
		return nil, nil
	}
	found, err := osv.Audit(ctx, cfg, packages)
	if err != nil {
		return nil, err
	}
	Looked(ctx, "Asked OSV about "+strs.Count(len(packages), "package"))
	var out []Finding
	for i, h := range holding {
		for _, advisory := range found[i] {
			out = append(out, flawed(h, advisory))
		}
	}
	return out, nil
}

// The finding of an advisory of a package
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
	about = append(about, fmt.Sprintf("It is the %s package %s, which %s has.", c.Ecosystem, named, from))
	if aliases := slices.DeleteFunc(slices.Clone(advisory.Aliases), func(a string) bool { return a == advisory.ID }); len(aliases) > 0 {
		about = append(about, "It is also known as "+strs.And(aliases)+".")
	}
	about = append(about, "OSV tells more at "+osv.Page(advisory.ID)+".")
	if advisory.Malware {
		finding.Severity = Critical
		finding.Title = fmt.Sprintf("%s is known malware, %s", named, advisory.ID)
		finding.About = strings.Join(append([]string{"OSV lists it as malware: code that steals keys or takes over the computer it runs on."},
			about...), " ")
		finding.Fix = "Remove it now. Then change every key and password this computer keeps, since it may have read them, and look for SSH " +
			"keys, scheduled tasks and startup files you did not add."
		return finding
	}
	finding.Title = fmt.Sprintf("%s has a known flaw, %s", named, advisory.ID)
	finding.About = strings.Join(about, " ")
	switch {
	case c.Fix != "":
		finding.Fix = strs.Full(c.Fix)
	case len(advisory.Fixed) > 0:
		finding.Fix = "Update it to " + strs.Or(advisory.Fixed[:min(3, len(advisory.Fixed))]) + " or later."
	default:
		finding.Fix = "No version fixes it yet. Remove it, or replace it with something else, if the flaw reaches what you use it for."
	}
	if c.Fix != "" && len(advisory.Fixed) > 0 {
		finding.Fix += " The flaw is fixed in " + strs.Or(advisory.Fixed[:min(3, len(advisory.Fixed))]) + "."
	}
	return finding
}
