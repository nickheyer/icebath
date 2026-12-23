package skills

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Surface describes an app surface where individual skills can be disabled.
type Surface struct {
	Name, Title string
	Also        []string
}

// Surfaces lists the apps where a skill can be turned off alone: every client kind, under the usual surface name of the kind, with
// the other names of the kind as Also (surface.Names), and last surface.Unstated, the surface a client of no stated kind is on.
var Surfaces = apps()

// apps builds Surfaces from the client kinds and surface.Unstated.
func apps() []Surface {
	titled := []Surface{{Name: surfaces.TUI, Title: "Terminal programs"}, {Name: surfaces.CLI, Title: "Shell sessions"},
		{Name: surfaces.Webapp, Title: "Web app"}, {Name: surfaces.Desktop, Title: "Desktop app"}, {Name: surfaces.Mobile, Title: "Mobile app"}}
	for i, app := range titled {
		names := surfaces.Names(app.Name)
		titled[i].Name, titled[i].Also = names[0], names[1:]
	}
	return append(titled, Surface{Name: surfaces.Unstated, Title: "Other clients"})
}

// SurfaceOf returns the name Surfaces lists surface under, given that name or another name of the same client kind in any letter case,
// or surface trimmed and lowercased when Surfaces does not list it.
func SurfaceOf(surface string) string {
	surface = surfaces.Normalize(surface)
	for _, app := range Surfaces {
		if app.Name == surface || slices.Contains(app.Also, surface) {
			return app.Name
		}
	}
	return surface
}

// SurfaceOptions returns config options for surfaces supporting per-app skill disabling.
func SurfaceOptions() []config.Option {
	options := make([]config.Option, len(Surfaces))
	for i, surface := range Surfaces {
		options[i] = config.Option{Value: surface.Name, Title: surface.Title}
	}
	return options
}

// known reports whether surface supports per-app skill disabling.
func known(surface string) bool {
	return slices.ContainsFunc(Surfaces, func(s Surface) bool { return s.Name == surface })
}

// Display labels for skill availability states.
const (
	On       = "On"
	Off      = "Off"
	OffHere  = "Off in this app"
	AlwaysOn = "Always on"
)

// State returns the display state for a skill on surface.
func (s *Scope) State(load, name, surface string) string {
	return s.Standing(surface).State(load, name)
}

// Standing caches global and per-app disabled skill sets for a surface.
type Standing struct {
	everywhere, here map[string]bool
}

// Standing loads global and per-app disabled skill sets for surface, given by any name SurfaceOf accepts.
func (s *Scope) Standing(surface string) Standing {
	out := Standing{everywhere: namesOf(s.Config.Get(skillsconfig.Disabled))}
	if surface = SurfaceOf(surface); surface != "" {
		table, _ := s.Config.Get(skillsconfig.PlatformDisabled).(map[string]any)
		out.here = namesOf(table[surface])
	}
	return out
}

// State returns the display state for a skill given its load name and declared name.
func (st Standing) State(load, name string) string {
	switch {
	case Essential(load):
		return AlwaysOn
	case st.everywhere[load] || st.everywhere[name]:
		return Off
	case st.here[load] || st.here[name]:
		return OffHere
	}
	return On
}

// CategoryState formats a summary state for a category given enabled and total counts.
func CategoryState(on, total int) string {
	switch {
	case on == total:
		return On
	case on == 0:
		return Off
	}
	return fmt.Sprintf("%d of %d on", on, total)
}

// CategoryTitle formats a slash-separated category slug for display.
func CategoryTitle(category string) string {
	if category == "" {
		return "Other"
	}
	parts := strings.Split(category, "/")
	for i, part := range parts {
		words := strings.FieldsFunc(part, func(r rune) bool { return r == '-' || r == '_' || r == ' ' })
		for j, word := range words {
			if spelled, ok := spelling(strings.ToLower(word)); ok {
				words[j] = spelled
			}
		}
		parts[i] = strs.Capital(strings.Join(words, " "))
	}
	return strings.Join(parts, " › ")
}

// spelling returns how a lowercase acronym or brand word is displayed and reports whether word is one.
func spelling(word string) (string, bool) {
	switch word {
	case "ai":
		return "AI", true
	case "api":
		return "API", true
	case "apis":
		return "APIs", true
	case "cli":
		return "CLI", true
	case "devops":
		return "DevOps", true
	case "github":
		return "GitHub", true
	case "gpu":
		return "GPU", true
	case "ios":
		return "iOS", true
	case "llm":
		return "LLM", true
	case "llms":
		return "LLMs", true
	case "macos":
		return "macOS", true
	case "mcp":
		return "MCP", true
	case "ml":
		return "ML", true
	case "mlops":
		return "MLOps", true
	case "pdf":
		return "PDF", true
	case "sql":
		return "SQL", true
	case "ui":
		return "UI", true
	case "ux":
		return "UX", true
	}
	return "", false
}

// CategoryAbout returns the category description from DESCRIPTION.md in the first matching skills root.
func (s *Scope) CategoryAbout(category string) string {
	return s.CategoryAbouts()(category)
}

// CategoryAbouts returns a cached lookup function for category descriptions.
func (s *Scope) CategoryAbouts() func(category string) string {
	dirs := s.Dirs()
	return func(category string) string {
		if category == "" {
			return ""
		}
		for _, dir := range dirs {
			if about := describedIn(filepath.Join(dir, filepath.FromSlash(category), "DESCRIPTION.md")); about != "" {
				return about
			}
		}
		return ""
	}
}

// alwaysOn returns an error explaining that an essential skill cannot be disabled.
func alwaysOn(name string) error {
	return fmt.Errorf("%s is always on because the agent's instructions rely on it.", name)
}

// KeepOff saves deduplicated disabled skill names globally or for surface, given by any name SurfaceOf accepts, and invalidates catalog
// caches.
func (s *Scope) KeepOff(names []string, surface string) error {
	set := map[string]bool{}
	for _, name := range names {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if Essential(name) {
			return alwaysOn(name)
		}
		set[name] = true
	}
	if surface = SurfaceOf(surface); surface != "" && !known(surface) {
		return unknownApp(surface)
	}
	list := sorted(set)
	var err error
	switch {
	case surface == "" && len(list) == 0:
		err = s.Config.Set(skillsconfig.Disabled, nil)
	case surface == "":
		err = s.Config.Set(skillsconfig.Disabled, list)
	case len(list) == 0:
		err = s.Config.Set(skillsconfig.PlatformDisabled+"."+surface, nil)
	default:
		err = s.Config.Set(skillsconfig.PlatformDisabled+"."+surface, list)
	}
	// Only catalog caches store disabled flags; disk file caches stay valid.
	s.registry.forgetCatalogs()
	if err == nil {
		s.registry.changed(s.Config.Profile())
	}
	return err
}

// unknownApp returns an error listing valid app surfaces.
func unknownApp(surface string) error {
	var names []string
	for _, known := range Surfaces {
		names = append(names, known.Name+" for "+strs.Lower(known.Title))
	}
	return fmt.Errorf("Skills cannot be turned on or off for %q alone, because it is not one of the apps that keep their own list: %s.",
		surface, strs.And(names))
}

// SetDisabled enables or disables skills globally or for surface, given by any name SurfaceOf accepts, returning modified names.
func (s *Scope) SetDisabled(names []string, enabled bool, surface string) ([]string, error) {
	if surface = SurfaceOf(surface); surface != "" && !known(surface) {
		return nil, unknownApp(surface)
	}
	current := namesOf(s.Config.Get(skillsconfig.Disabled))
	if surface != "" {
		table, _ := s.Config.Get(skillsconfig.PlatformDisabled).(map[string]any)
		current = namesOf(table[surface])
	}
	var changed []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		switch {
		case name == "":
		case Essential(name) && !enabled:
			return nil, alwaysOn(name)
		case Essential(name), current[name] == !enabled:
		default:
			current[name] = !enabled
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	off := make([]string, 0, len(current))
	for name, isOff := range current {
		if isOff {
			off = append(off, name)
		}
	}
	return changed, s.KeepOff(off, surface)
}

// listed extracts string items from a slice or single string config value.
func listed(value any) []string {
	switch list := value.(type) {
	case []string:
		return list
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case string:
		return []string{list}
	}
	return nil
}

// Guard registers config validation and write hooks for disabled skills and trusted projects.
func (r *Registry) Guard(cfg *config.Config) {
	cfg.Guard(skillsconfig.Disabled, config.Guard{
		Check: func(_ *config.Config, _ string, value any) error {
			for _, name := range listed(value) {
				if Essential(strings.TrimSpace(name)) {
					return alwaysOn(name)
				}
			}
			return nil
		},
		Write: func(cfg *config.Config, _ string, value any) (bool, error) {
			return true, r.Scope(cfg, "").KeepOff(listed(value), "")
		},
	})
	cfg.Guard(skillsconfig.PlatformDisabled, config.Guard{Check: r.checkApps, Write: r.writeApps})
	cfg.Guard(skillsconfig.TrustedProjectDirs, config.Guard{Check: r.checkTrusted, Write: r.writeTrusted})
}

// appAt parses the surface name and subkey suffix from a platform_disabled config key.
func appAt(key string) (surface, rest string) {
	surface, rest, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(key, skillsconfig.PlatformDisabled), "."), ".")
	return surface, rest
}

// checkApps validates writes to platform_disabled.
func (r *Registry) checkApps(_ *config.Config, key string, value any) error {
	surface, rest := appAt(key)
	tables := map[string]any{surface: value}
	switch {
	case rest != "":
		return errors.New("Per-app disabled skills must be set to a full list.")
	case surface == "":
		tables, _ = value.(map[string]any)
	}
	for app, names := range tables {
		if !known(SurfaceOf(app)) {
			return unknownApp(app)
		}
		for _, name := range listed(names) {
			if Essential(strings.TrimSpace(name)) {
				return alwaysOn(name)
			}
		}
	}
	return nil
}

// writeApps routes platform_disabled config writes through KeepOff.
func (r *Registry) writeApps(cfg *config.Config, key string, value any) (bool, error) {
	if err := r.checkApps(cfg, key, value); err != nil {
		return true, err
	}
	scope := r.Scope(cfg, "")
	if surface, _ := appAt(key); surface != "" {
		return true, scope.KeepOff(listed(value), surface)
	}
	tables, _ := value.(map[string]any)
	// Lists given under another name of an app join the app's own list.
	off := map[string][]string{}
	for app, names := range tables {
		off[SurfaceOf(app)] = append(off[SurfaceOf(app)], listed(names)...)
	}
	for _, known := range Surfaces {
		if err := scope.KeepOff(off[known.Name], known.Name); err != nil {
			return true, err
		}
	}
	return true, nil
}

// checkTrusted validates writes to trusted_project_dirs.
func (r *Registry) checkTrusted(cfg *config.Config, _ string, value any) error {
	_, err := r.Scope(cfg, "").trustable(listed(value))
	return err
}

// writeTrusted routes trusted_project_dirs config writes through KeepTrusted.
func (r *Registry) writeTrusted(cfg *config.Config, _ string, value any) (bool, error) {
	if value == nil {
		return true, r.Scope(cfg, "").KeepTrusted(nil)
	}
	return true, r.Scope(cfg, "").KeepTrusted(listed(value))
}
