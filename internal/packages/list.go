package packages

import (
	"runtime"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Standing represents the installation state of a package or Python set.
type Standing int

const (
	// Package or set is not installed.
	Absent Standing = iota
	// Installed at the currently pinned version.
	Current
	// Installed at an older version or outdated extra pins.
	Outdated
	// Recorded as installed, but files are missing or failed health checks.
	Broken
	// Not supported on the current platform.
	Unsupported
)

// installed reports whether s represents an installed (possibly outdated or broken) state.
func (s Standing) installed() bool {
	return s == Current || s == Outdated || s == Broken
}

// Program summarizes an installable program or Python set and its status for the active profile.
type Program struct {
	Name, Title, About, Feature string
	// Key of the settings section that configures the feature using the program, or empty when none does.
	Section  string
	Standing Standing
	// Platform incompatibility reason, empty if supported.
	Unsupported string
	// True for Python dependency sets rather than standalone tools.
	Python bool
	// Installed version, active pinned version, and default build version.
	Version, Pinned, Build string
	// Optional indicates on-demand tools, and Default tools installed automatically unless removed.
	Optional, Default bool
	// True if this default package was explicitly removed by the profile.
	Removed bool
	// True if required, an active default, or used by this profile.
	Used bool
	// True if another profile uses this package, preventing disk removal.
	Shared bool
	// True if a Python set was re-resolved to newer versions than built-in pins.
	Updated bool
	// Installed programs or sets that depend on this package.
	NeededBy []string
	// True if the Nix package that installed icebath supplies this program, so the managed store does not install it.
	Provided bool
	// True for files a feature keeps itself, such as tokenizers, which it downloads again when they are removed.
	Kept bool
	// Bytes the kept files take on disk, zero for programs.
	Size int64
}

// List returns all non-internal programs, Python sets, and Keepings with their status and profile choices.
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
		program := Program{Name: name, Title: name, About: p.About, Feature: p.Feature, Section: p.Section, Standing: standings[name],
			Unsupported: p.unavailable(target), Optional: p.optionalOn(target), Default: p.Default, Removed: own.removed[name],
			Used: h.usedWith(own, name), Shared: shared(name), Build: p.Pin.Version, NeededBy: needing(name, dependents, sets)}
		program.Pinned, _ = l.version(name)
		program.Provided = program.Standing == Absent && h.provided(cfg, p) != ""
		// On Termux, packages track the repository version rather than a built-in pin.
		if p.termux(target) {
			program.Build = ""
		}
		var pinned *string
		if v, ok := l.version(name); ok {
			pinned = &v
		}
		if got, ok := f.pinned(name, pinned, l.identity(name, target)).get(name); ok && program.Standing.installed() {
			program.Version = got.Version
		}
		out = append(out, program)
	}
	for _, set := range sets {
		out = append(out, Program{Name: set.Name, Title: set.Title, About: set.About, Feature: set.Feature, Section: set.Section,
			Standing: set.Standing, Unsupported: set.Unsupported, Python: true, Used: own.used[set.Name], Shared: shared(set.Name),
			Updated: set.Updated})
	}
	return append(out, keepingPrograms(h.Keepings(cfg))...), nil
}

// standing evaluates a package's Standing from facts.json and disk state without mutating anything.
func (h *Packages) standing(p *Package, l *lockfile, f *facts, s *store, target string) Standing {
	if p.unavailable(target) != "" {
		return Unsupported
	}
	var pinned *string
	if v, ok := l.version(p.Name); ok {
		pinned = &v
	}
	f = f.pinned(p.Name, pinned, l.identity(p.Name, target))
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

// dependents maps each dependency package name to installed packages that require it.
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

// needing returns installed programs and Python sets that depend on name.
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
