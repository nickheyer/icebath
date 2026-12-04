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

// An old default's removal carried over to the package that replaced it
var retired = map[string]string{"agent-browser": "chromium"}

// Current name of a default package
func canonicalDefault(name string) string {
	if successor, ok := retired[name]; ok {
		return successor
	}
	return name
}

// What one profile chose of the programs of this computer: the defaults it removed, which its installs skip, and the programs and Python sets
// it uses, which stay on this computer while it does
type choices struct {
	removed, used map[string]bool
}

// Folder of what a profile keeps of the programs: its choices, its past runs and the folders its features installed Node packages in; the
// shared state folder while no profile is in use
func (h *Packages) own(profile string) string {
	if profile == "" {
		return h.stateDir()
	}
	return filepath.Join(h.config.ProfileDir(profile), "programs")
}

// File of a profile's choices
func (h *Packages) choicesPath(profile string) string {
	return filepath.Join(h.own(profile), "choices.json")
}

// Choices of the profiles read, kept until a record changes. Every caller only reads them, a change made to copies of them
var keptChoices kept[choices]

// Choices of a profile, a damaged record refusing rather than installing again what the profile removed or deleting what it uses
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
			return c, Failure("Programs", fmt.Sprintf("The record in %s cannot be read: %v", path, err), "Fix or delete the file, then try again.")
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

// Changes a profile's choices under the record's lock, by every process of the machine, writing only on change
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

// One profile using one program or Python set, as this process last recorded it
type use struct {
	profile, name string
}

// Records that the profile of the settings uses a program or Python set, so it stays on this computer while it does. Once a process for
// each, a failure to record only logged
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
		log.Warn().Msgf("packages: could not record that the profile %s uses %s: %v", profile, name, err)
		return
	}
	h.remembered.Store(key, true)
}

// Names of the profiles of this computer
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

// Whether a profile with the choices uses a program or Python set: one icebath needs, a default it kept, or one it installed or a feature of
// it ran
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

// What the profiles of this computer but the one named chose, and whether the choices of one of them do not read, which counts as that
// profile using everything, so nothing it may use is deleted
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

// Whether a profile other than the one named uses a program or Python set, which keeps it on this computer
func (h *Packages) usedElsewhere(profile, name string) bool {
	others, blind := h.elsewhere(profile)
	return blind || slices.ContainsFunc(others, func(c choices) bool { return h.usedWith(c, name) })
}

// Optional defaults among the names this machine carries, leaving out gaps and those the profile removed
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

// Required packages of the names this machine carries: neither optional nor internal, and built for it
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
