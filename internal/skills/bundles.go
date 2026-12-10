package skills

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Bundle groups multiple skills under one slash command, loaded from a YAML file in the bundles directory.
type Bundle struct {
	Name string
	// Slash command name without the leading slash.
	Slug   string
	Skills []string
	// Source YAML file path.
	Path        string
	Description string
	// Instruction sent to the model alongside the loaded skills.
	Instruction string
}

// BundlesDir returns the absolute path to the profile's skill bundles directory.
func (s *Scope) BundlesDir() string {
	return s.expandVars(s.Config.GetPath(skillsconfig.BundlesDir))
}

// bundleFiles returns bundle YAML paths sorted alphabetically, .yaml before .yml.
func (s *Scope) bundleFiles() []string {
	entries, err := os.ReadDir(s.BundlesDir())
	if err != nil {
		return nil
	}
	fold := func(name string) string { return name }
	if runtime.GOOS == "windows" {
		fold = strings.ToLower
	}
	var out []string
	for _, ext := range []string{".yaml", ".yml"} {
		var names []string
		for _, entry := range entries {
			if strings.HasSuffix(fold(entry.Name()), ext) {
				names = append(names, entry.Name())
			}
		}
		slices.SortFunc(names, func(a, b string) int { return strings.Compare(fold(a), fold(b)) })
		for _, name := range names {
			out = append(out, filepath.Join(s.BundlesDir(), name))
		}
	}
	return out
}

// parseBundle parses a bundle file, returning false with a warning log if unusable.
func parseBundle(data []byte, path string) (Bundle, bool, error) {
	content, err := strictText(data, path)
	if err != nil {
		return Bundle{}, false, fmt.Errorf("cannot read bundle file %s: %w", path, err)
	}
	parsed, err := decodeYAML(content)
	if err != nil {
		log.Warn().Str("path", path).AnErr("err", err).Msg("skills: skipping bundle with invalid YAML")
		return Bundle{}, false, nil
	}
	skip := func(reason string) (Bundle, bool, error) {
		log.Warn().Str("path", path).Msg("skills: skipping bundle: " + reason)
		return Bundle{}, false, nil
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return skip("not a mapping")
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	name := stem
	if config.Truthy(m["name"]) {
		name = text(m["name"])
	}
	if name = strings.TrimSpace(name); name == "" {
		return skip("missing name")
	}
	items, isList := m["skills"].([]any)
	if !isList || len(items) == 0 {
		return skip("missing skills list")
	}
	var members []string
	empty := 0
	for _, item := range items {
		member := strings.TrimSpace(text(item))
		if item == nil || member == "" {
			empty++
			continue
		}
		members = append(members, member)
	}
	if len(members) == 0 {
		return skip("empty skills list")
	}
	if empty > 0 {
		log.Warn().Str("path", path).Int("count", empty).Msg("skills: ignoring empty skill entries in bundle")
	}
	slug := Slug(name)
	if slug == "" {
		return skip("empty slug")
	}
	description := strings.TrimSpace(text(m["description"]))
	if description == "" {
		description = plainDescription(len(members))
	}
	return Bundle{Name: name, Slug: slug, Skills: members, Path: path, Description: description, Instruction: strings.TrimSpace(text(m["instruction"]))}, true, nil
}

// plainDescription generates a fallback description when a bundle omits one.
func plainDescription(skills int) string {
	return "Loads " + strs.Count(skills, "skill") + " at once"
}

// Bundles returns all valid bundles keyed by slug, keeping the first file when slugs collide.
func (s *Scope) Bundles() (map[string]Bundle, error) {
	out := map[string]Bundle{}
	for _, path := range s.bundleFiles() {
		bundle, ok, err := readBundle(path)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if prior, taken := out[bundle.Slug]; taken {
			log.Warn().Str("command", "/"+bundle.Slug).Str("skipped", path).Str("kept", prior.Path).
				Msg("skills: duplicate bundle slash command, keeping first")
			continue
		}
		out[bundle.Slug] = bundle
	}
	return out, nil
}

// BundleList returns all valid bundles sorted by slug.
func (s *Scope) BundleList() ([]Bundle, error) {
	bundles, err := s.Bundles()
	if err != nil {
		return nil, err
	}
	out := make([]Bundle, 0, len(bundles))
	for _, bundle := range bundles {
		out = append(out, bundle)
	}
	slices.SortFunc(out, func(a, b Bundle) int { return cmp.Compare(a.Slug, b.Slug) })
	return out, nil
}

// Bundle looks up a bundle by name or slug.
func (s *Scope) Bundle(name string) (Bundle, bool, error) {
	bundles, err := s.Bundles()
	if err != nil {
		return Bundle{}, false, err
	}
	bundle, ok := bundles[Slug(name)]
	return bundle, ok, nil
}

// marked wraps an error message with a target sentinel error for errors.Is matching.
type marked struct {
	text   string
	target error
}

func (m marked) Error() string        { return m.text }
func (m marked) Is(target error) bool { return target == m.target }

// bundlePath returns the existing file path for a bundle slug, or a new path in BundlesDir.
func (s *Scope) bundlePath(name string) (string, error) {
	slug := Slug(name)
	if slug == "" {
		return "", fmt.Errorf("bundle name %q must contain at least one letter or digit.", name)
	}
	if bundles, err := s.Bundles(); err == nil {
		if have, ok := bundles[slug]; ok {
			return have.Path, nil
		}
	}
	return filepath.Join(s.BundlesDir(), slug+".yaml"), nil
}

// SaveBundle writes a bundle YAML file, refusing to overwrite an existing one unless overwrite is true.
func (s *Scope) SaveBundle(name string, skills []string, description, instruction string, overwrite bool) (string, error) {
	if name = strings.TrimSpace(name); name == "" {
		return "", errors.New("Bundle name is required.")
	}
	var members []string
	for _, skill := range skills {
		if skill = strings.TrimSpace(skill); skill != "" {
			members = append(members, skill)
		}
	}
	if len(members) == 0 {
		return "", errors.New("A bundle requires at least one skill.")
	}
	path, err := s.bundlePath(name)
	if err != nil {
		return "", err
	}
	if fsx.Exists(path) && !overwrite {
		return "", marked{fmt.Sprintf("A bundle with that name already exists at %s.", path), fs.ErrExist}
	}
	// Omit auto-generated fallback descriptions so they update if the skill count changes.
	if have, ok, _ := s.Bundle(name); description == plainDescription(len(members)) || ok && description == plainDescription(len(have.Skills)) {
		description = ""
	}
	content := struct {
		Name        string   `yaml:"name"`
		Skills      []string `yaml:"skills"`
		Description string   `yaml:"description,omitempty"`
		Instruction string   `yaml:"instruction,omitempty"`
	}{name, members, description, instruction}
	data, err := yaml.Marshal(content)
	if err != nil {
		return "", err
	}
	err = fsx.Replace(path, data, 0o644)
	drop(kept, &kept.bundles, path)
	return path, err
}

// DeleteBundle removes the YAML file for the named bundle.
func (s *Scope) DeleteBundle(name string) (string, error) {
	path, err := s.bundlePath(name)
	if err != nil {
		return "", err
	}
	if !fsx.Exists(path) {
		return "", marked{fmt.Sprintf("No bundle found at %s. View bundles in /skills.", path), fs.ErrNotExist}
	}
	err = os.Remove(path)
	drop(kept, &kept.bundles, path)
	return path, err
}

// invokeBundle builds an invocation message for a named bundle, returning false if missing or no skills load.
func (s *Scope) invokeBundle(ctx context.Context, name, instruction string) (Invocation, bool, error) {
	bundles, err := s.Bundles()
	if err != nil {
		return Invocation{}, false, err
	}
	key, ok := resolveKey(name, bundles)
	if !ok {
		return Invocation{}, false, nil
	}
	bundle := bundles[key]
	names, missing, disabled, blocks := s.blocks(ctx, bundle.Skills, func(id string) (loaded, bool) { return s.load(ctx, id) }, func(string) string {
		return fmt.Sprintf("[Loaded as part of the \"%s\" skill bundle.]", bundle.Name)
	}, blockOptions{disabled: s.Disabled()})
	if len(blocks) == 0 {
		return Invocation{}, false, fmt.Errorf("Failed to load any skill from bundle %s: %s.", bundle.Name, Missing(append(missing, disabled...)))
	}
	header := scaffold(fmt.Sprintf("\"%s\" skill bundle", bundle.Name), names, []string{"Bundle: " + bundle.Name}, missing, disabled, bundle.Instruction, instruction)
	return Invocation{Message: strings.Join(append([]string{header}, blocks...), "\n\n"), Loaded: names, Missing: missing}, true, nil
}
