package skills

import (
	"path/filepath"
	"strings"
)

// Absent says why a slash command names a skill and still loads none.
type Absent struct {
	// Name is the skill's declared name.
	Name string
	// Install is the hub identifier that installs the skill, for an optional skill icebath offers that is not installed. It is empty
	// for an installed skill that is turned off.
	Install string
}

// Absent looks command, a slash command name that no command answered, up among the skills that exist and cannot be invoked: an
// installed skill that is turned off, or an optional skill icebath offers that is not installed. It reports false when no such skill
// answers to the command, so the caller says the command does not exist.
func (s *Scope) Absent(command string) (Absent, bool) {
	command = strings.TrimSpace(command)
	slug := Slug(command)
	if slug == "" {
		return Absent{}, false
	}
	disabled := s.Disabled()
	// An installed skill answers to its name whatever keeps it from loading, so it is never reported as one to install.
	installed := false
	for _, e := range s.catalog(true, true) {
		file, ok := readSkill(e.Path)
		if !ok || !file.strict {
			continue
		}
		name := filepath.Base(e.Dir())
		if v, ok := file.fm["name"]; ok {
			if name, ok = v.(string); !ok {
				continue
			}
		}
		if Slug(name) != slug {
			continue
		}
		installed = true
		if e.Status == Unique && disabled[name] && s.compatible(file.fm) {
			return Absent{Name: name}, true
		}
	}
	for _, p := range s.Plugins() {
		qualified := p.Qualified()
		if !strings.EqualFold(qualified, command) {
			continue
		}
		installed = true
		if (disabled[qualified] || disabled[p.Name]) && s.compatible(p.Frontmatter) {
			return Absent{Name: qualified}, true
		}
	}
	if installed {
		return Absent{}, false
	}
	for _, o := range s.offers() {
		if Slug(o.name) == slug {
			return Absent{Name: o.name, Install: "official/" + o.installPath}, true
		}
	}
	return Absent{}, false
}
