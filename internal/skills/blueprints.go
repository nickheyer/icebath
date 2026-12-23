package skills

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Blueprint defines a scheduled automation parsed from metadata.icebath.blueprint in SKILL.md.
type Blueprint struct {
	Skill    string
	Schedule string
	// Delivery target for run output, defaulting to "origin".
	Deliver string
	// Prompt override for each run, or nil to use the skill default.
	Prompt *string
	// Runs the skill script directly without invoking the agent.
	NoAgent         bool
	Model, Provider *string
	// Toolsets enabled for runs, or nil to use the defaults.
	Toolsets []string
}

// parseBlueprint parses a Blueprint from SKILL.md content, returning nil if none is defined.
func parseBlueprint(content string) (*Blueprint, error) {
	stripped := strings.TrimLeftFunc(strings.TrimLeft(content, "\uFEFF"), unicode.IsSpace)
	if !strings.HasPrefix(stripped, "---") {
		return nil, nil
	}
	end := strings.Index(stripped[3:], "\n---")
	if end < 0 {
		return nil, nil
	}
	parsed, err := decodeYAML(stripped[3 : end+3])
	fm, _ := parsed.(map[string]any)
	if err != nil || len(fm) == 0 {
		return nil, nil
	}
	raw, ok := Frontmatter(fm).Meta()["blueprint"]
	if !ok || raw == nil {
		return nil, nil
	}
	spec := mapping(raw)
	if spec == nil {
		return nil, errors.New("metadata.icebath.blueprint in SKILL.md must be a mapping.")
	}
	schedule := strings.TrimSpace(text(spec["schedule"]))
	if schedule == "" {
		return nil, errors.New("blueprint is missing a schedule.")
	}
	toolsets, isList := spec["enabled_toolsets"].([]any)
	if spec["enabled_toolsets"] != nil && !isList {
		return nil, errors.New("enabled_toolsets must be a list.")
	}
	out := &Blueprint{Skill: strings.TrimSpace(text(fm["name"])), Schedule: schedule, Deliver: "origin", NoAgent: config.Truthy(spec["no_agent"])}
	if v, ok := spec["deliver"]; ok {
		out.Deliver = cmp.Or(strings.TrimSpace(text(v)), "origin")
	}
	if v, ok := spec["prompt"]; ok && v != nil {
		prompt := text(v)
		out.Prompt = &prompt
	}
	for key, target := range map[string]**string{"model": &out.Model, "provider": &out.Provider} {
		if config.Truthy(spec[key]) {
			value := strings.TrimSpace(text(spec[key]))
			*target = &value
		}
	}
	for _, t := range toolsets {
		if t != nil {
			out.Toolsets = append(out.Toolsets, text(t))
		}
	}
	return out, nil
}

// Blueprint returns the first matching skill's blueprint under the profile directory, or nil if none exists.
func (s *Scope) Blueprint(name string) (*Blueprint, error) {
	var found *Blueprint
	var problem error
	root := filepath.Clean(s.Dir())
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Name() != "SKILL.md" || filepath.Dir(p) == root || filepath.Base(filepath.Dir(p)) != name {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if !utf8.Valid(data) {
			problem = fmt.Errorf("%s is not valid UTF-8 text.", p)
			return fs.SkipAll
		}
		if found, problem = parseBlueprint(string(data)); problem != nil || found != nil {
			if found != nil && found.Skill == "" {
				found.Skill = name
			}
			return fs.SkipAll
		}
		return nil
	})
	return found, problem
}
