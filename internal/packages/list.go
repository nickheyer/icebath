package packages

import (
	"runtime"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where a package or a Python set stands on this machine
type Standing int

const (
	// Not installed
	Absent Standing = iota
	// Installed as this build pins it
	Current
	// Installed at another version than its pin, or a Python set built with older pins
	Outdated
	// Recorded as installed, but its files are gone or no longer run
	Broken
	// No build of it for this machine
	Unsupported
)

// Whether something stands installed, at its pin or not, broken or not
func (s Standing) installed() bool {
	return s == Current || s == Outdated || s == Broken
}

// A program a person can install: a package, or a Python set a feature runs in, with how it stands on this computer, the feature that needs
// it and what the profile chose of it
type Program struct {
	Name, Title, About, Feature string
	Standing                    Standing
	// Why it can't be installed on this machine, empty when it can
	Unsupported string
	// A Python set rather than a program of its own: installed, updated and removed, never pinned to a version
	Python bool
	// Version installed, empty when none is; the one pinned, empty when there is none; and the one this build pins
	Version, Pinned, Build string
	// Installed only when asked for, and installed with the others though optional
	Optional, Default bool
	// A default the profile removed, which its installs skip
	Removed bool
	// The profile uses it: icebath needs it, it is a default the profile kept, or the profile installed it or a feature of it ran it
	Used bool
	// Another profile uses it, so removing it from this one keeps it on this computer
	Shared bool
	// A Python set worked out again for newer packages than this build pins
	Updated bool
	// What is installed that needs it, as a person calls each, which keeps it from being removed
	NeededBy []string
}

// Every program and Python set a person can install with how each stands and what the profile of the settings chose of it, read once without
// running, hashing or changing anything
func (h *Packages) List(cfg *config.Config) ([]Program, error) {
	l := h.lock()
	target := CurrentTarget()
	s := h.store()
	f, err := readFacts(s.root, false)
	if err != nil {
		return nil, err
	}
	profile := cfg.Profile()
	own, err := h.choicesOf(profile)
	if err != nil {
		return nil, err
	}
	others, blind := h.elsewhere(profile)
	shared := func(name string) bool {
		return blind || slices.ContainsFunc(others, func(c choices) bool { return h.usedWith(c, name) })
	}
	sets, err := h.ExtraStates()
	if err != nil {
		return nil, err
	}
	byName, _ := h.index()
	standings := map[string]Standing{}
	for name, p := range byName {
		standings[name] = h.standing(p, l, f, s, target)
	}
	names := h.Names()
	dependents := h.dependents(names, standings, target)
	var out []Program
	for _, name := range names {
		p := byName[name]
		if p.Internal {
			continue
		}
		program := Program{Name: name, Title: name, About: p.About, Feature: p.Feature, Standing: standings[name], Unsupported: p.Missing(target),
			Optional: p.Optional, Default: p.Default, Removed: own.removed[name], Used: h.usedWith(own, name), Shared: shared(name), Build: p.Pin.Version,
			NeededBy: needing(name, dependents, sets)}
		program.Pinned, _ = l.version(name)
		// What Termux's repository serves is the build a phone installs, never the version the declaration pins
		if p.termux(target) {
			program.Build = ""
		}
		if got, ok := f.get(name); ok && program.Standing.installed() {
			program.Version = got.Version
		}
		out = append(out, program)
	}
	for _, set := range sets {
		out = append(out, Program{Name: set.Name, Title: set.Title, About: set.About, Feature: set.Feature, Standing: set.Standing,
			Unsupported: set.Unsupported, Python: true, Used: own.used[set.Name], Shared: shared(set.Name), Updated: set.Updated})
	}
	return append(out, keepingPrograms(h.Keepings(cfg))...), nil
}

// Where a package stands from facts read once, never writing: none for this machine, not installed, installed at its pin or at another, or
// recorded with files that are gone or no longer run
func (h *Packages) standing(p *Package, l *lockfile, f *facts, s *store, target string) Standing {
	if p.Missing(target) != "" {
		return Unsupported
	}
	got, ok := f.get(p.Name)
	if !ok {
		return Absent
	}
	if !f.installed(p.Name, s.root, nil, nil) {
		return Broken
	}
	if bin := p.binary(s.entry(got.Entry), target); bin != "" && (!fsx.IsFile(bin) || runtime.GOOS != "windows" && !fsx.Executable(bin)) {
		return Broken
	}
	if p.termux(target) && !termuxLinked(s.entry(got.Entry)) {
		return Broken
	}
	var version *string
	if v, ok := l.version(p.Name); ok {
		version = &v
	}
	if f.matches(p.Name, version, l.identity(p.Name, target)) && l.planned(p, target) {
		return Current
	}
	return Outdated
}

// Programs installed that go after each package on the target, by the package, each in the order of the names given
func (h *Packages) dependents(names []string, standings map[string]Standing, target string) map[string][]string {
	byName, _ := h.index()
	out := map[string][]string{}
	for _, other := range names {
		p := byName[other]
		if p.Internal || !standings[other].installed() {
			continue
		}
		for _, dep := range p.depsOn(target) {
			if dep != other && !slices.Contains(out[dep], other) {
				out[dep] = append(out[dep], other)
			}
		}
	}
	return out
}

// What is installed that needs a package, as a person calls each: the programs it goes before, and every Python set for the Python and
// uv they run on
func needing(name string, dependents map[string][]string, sets []ExtraState) []string {
	out := slices.Clone(dependents[name])
	if name == Python || name == UV {
		for _, set := range sets {
			if set.Standing.installed() {
				out = append(out, set.Title)
			}
		}
	}
	return out
}
