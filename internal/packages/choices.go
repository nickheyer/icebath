package packages

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Maps retired default package names to their replacements.
var retired = map[string]string{"agent-browser": "chromium"}

// canonicalDefault returns the current package name for a potentially retired default.
func canonicalDefault(name string) string {
	if successor, ok := retired[name]; ok {
		return successor
	}
	return name
}

// choices tracks the default packages a profile opted out of and the packages and Python sets it uses.
type choices struct {
	removed, used map[string]bool
}

// own returns the profile's package state directory, or the shared state directory when no profile is active.
func (h *Packages) own(profile string) string {
	if profile == "" {
		return h.stateDir()
	}
	return filepath.Join(h.config.ProfileDir(profile), "programs")
}

// choicesPath returns the path to a profile's choices.json file.
func (h *Packages) choicesPath(profile string) string {
	return filepath.Join(h.own(profile), "choices.json")
}

// Memoized choices.json records; callers must clone maps before mutating.
var keptChoices kept[choices]

// choicesOf loads a profile's choices, returning an error if the file is corrupt.
func (h *Packages) choicesOf(profile string) (choices, error) {
	path := h.choicesPath(profile)
	return keptChoices.of(path, func() (choices, error) {
		c := choices{removed: map[string]bool{}, used: map[string]bool{}}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return c, nil
		}
		var doc struct {
			Removed []string `json:"removed"`
			Used    []string `json:"used"`
		}
		if err == nil {
			err = json.Unmarshal(data, &doc)
		}
		if err != nil {
			return c, Failure("Programs", fmt.Sprintf("Could not read %s: %v", path, err), "Fix or delete the file, then try again.")
		}
		for _, name := range doc.Removed {
			c.removed[canonicalDefault(name)] = true
		}
		for _, name := range doc.Used {
			c.used[canonicalDefault(name)] = true
		}
		return c, nil
	})
}

// choose updates a profile's choices under a file lock, writing only when modified.
func (h *Packages) choose(profile string, change func(c choices)) error {
	if profile == "" {
		return nil
	}
	path := h.choicesPath(profile)
	release, err := lockDocument(path)
	if err != nil {
		return err
	}
	defer release()
	current, err := h.choicesOf(profile)
	if err != nil {
		return err
	}
	updated := choices{removed: maps.Clone(current.removed), used: maps.Clone(current.used)}
	change(updated)
	if maps.Equal(updated.removed, current.removed) && maps.Equal(updated.used, current.used) {
		return nil
	}
	h.remembered.Range(func(key, _ any) bool {
		if key.(use).profile == profile {
			h.remembered.Delete(key)
		}
		return true
	})
	return writeJSON(path, map[string]any{"schema": 1, "removed": slices.Sorted(maps.Keys(updated.removed)),
		"used": slices.Sorted(maps.Keys(updated.used))})
}

// use identifies a recorded package or Python set usage for a profile.
type use struct {
	profile, name string
}

// uses records that the active profile uses name, once per process.
func (h *Packages) uses(cfg *config.Config, name string) {
	if cfg == nil || cfg.Profile() == "" {
		return
	}
	profile := cfg.Profile()
	key := use{profile: profile, name: name}
	if _, done := h.remembered.Load(key); done && fsx.IsFile(h.choicesPath(profile)) {
		return
	}
	if err := h.choose(profile, func(c choices) { c.used[name] = true }); err != nil {
		log.Warn().Msgf("packages: failed to record %s usage for profile %s: %v", name, profile, err)
		return
	}
	h.remembered.Store(key, true)
}

// profiles returns sorted names of all valid local profiles.
func (h *Packages) profiles() []string {
	found, _ := filepath.Glob(h.config.ProfileDir("*"))
	var out []string
	for _, dir := range found {
		if name := filepath.Base(dir); config.Named(name) && fsx.IsDir(dir) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// usedWith reports whether a profile with choices c uses name.
func (h *Packages) usedWith(c choices, name string) bool {
	if c.used[name] {
		return true
	}
	p, err := h.Package(name)
	if err != nil || p.Internal || p.Missing(CurrentTarget()) != "" {
		return false
	}
	return !p.Optional || p.Default && !c.removed[name]
}

// elsewhere loads choices for all other profiles; unreadable files set blind=true so shared packages are preserved.
func (h *Packages) elsewhere(profile string) ([]choices, bool) {
	var out []choices
	blind := false
	for _, other := range h.profiles() {
		if other == profile {
			continue
		}
		c, err := h.choicesOf(other)
		if err != nil {
			blind = true
			continue
		}
		out = append(out, c)
	}
	return out, blind
}

// usedElsewhere reports whether any other profile uses name.
func (h *Packages) usedElsewhere(profile, name string) bool {
	others, blind := h.elsewhere(profile)
	return blind || slices.ContainsFunc(others, func(c choices) bool { return h.usedWith(c, name) })
}

// defaults filters names to supported optional default packages not removed by the profile.
func (h *Packages) defaults(names []string, removed map[string]bool) []string {
	target := CurrentTarget()
	var out []string
	for _, name := range names {
		if p, err := h.Package(name); err == nil && p.Default && !p.Internal && !removed[name] && p.Missing(target) == "" {
			out = append(out, name)
		}
	}
	return out
}

// required filters names to supported non-optional, non-internal packages.
func (h *Packages) required(names []string) ([]string, error) {
	target := CurrentTarget()
	var out []string
	for _, name := range names {
		p, err := h.Package(name)
		if err != nil {
			return nil, err
		}
		if !p.Internal && !p.Optional && p.Missing(target) == "" {
			out = append(out, name)
		}
	}
	return out, nil
}
