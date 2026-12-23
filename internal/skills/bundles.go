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
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// bundleWait is how long a bundle change waits for another change to the same bundles folder to finish.
const bundleWait = 10 * time.Second

// holdBundles takes the bundles folder's lock, so a save, rename or delete reads and changes the folder in one step. No other change to
// the folder, in this process or another, runs during that step.
func (s *Scope) holdBundles(ctx context.Context) (func(), error) {
	release, err := fsx.Lock(ctx, filepath.Join(s.BundlesDir(), ".bundles.lock"), bundleWait)
	if err != nil {
		return nil, fmt.Errorf("Failed to lock the skill bundles folder %s, so nothing changed: %s", s.BundlesDir(),
			strs.Sentence(err.Error()))
	}
	return release, nil
}

// sameFile reports whether paths a and b lead to one file, folding letter case where this computer's file system ignores it.
func sameFile(a, b string) bool {
	return fsx.Fold(filepath.Clean(a)) == fsx.Fold(filepath.Clean(b))
}

// Saving is a bundle to save: what it loads, whether it may replace the bundle that has its slash command, and the bundle it renames.
type Saving struct {
	Name   string
	Skills []string
	// Description shown with the bundle's slash command. An empty description, or the plain description a skill count gives, is left
	// out of the file, so the plain description follows the skill count.
	Description string
	// Instruction sent to the model alongside the loaded skills.
	Instruction string
	// Overwrite lets the bundle replace the bundle or file that has its slash command.
	Overwrite bool
	// From is the bundle this save renames, by its name or its slash command, or empty. The save removes that bundle in the same step,
	// and a rename with an empty skill list keeps the renamed bundle's skills, description and instruction.
	From string
}

// SaveBundle writes a bundle YAML file and returns the bundle as saved. It refuses a name with a slash command another bundle already
// has, unless Overwrite is set. With From set it renames that bundle in the same locked step: it writes the new file, then removes the
// old file, and puts back what the new file replaced when the old file cannot be removed, so the old bundle stays whole and never sits
// beside its renamed copy. A missing From is fs.ErrNotExist, a name another bundle has is fs.ErrExist, and a name or skill list that
// cannot make a bundle is fs.ErrInvalid.
func (s *Scope) SaveBundle(ctx context.Context, save Saving) (Bundle, error) {
	name := strings.TrimSpace(save.Name)
	if name == "" {
		return Bundle{}, marked{"Give the bundle a name.", fs.ErrInvalid}
	}
	slug := Slug(name)
	if slug == "" {
		return Bundle{}, marked{fmt.Sprintf("The bundle name %s needs at least one letter or digit.", strs.Typed(name)), fs.ErrInvalid}
	}
	release, err := s.holdBundles(ctx)
	if err != nil {
		return Bundle{}, err
	}
	defer release()
	bundles, err := s.Bundles()
	if err != nil {
		return Bundle{}, err
	}
	from, renaming := Bundle{}, strings.TrimSpace(save.From) != ""
	if renaming {
		var ok bool
		if from, ok = bundles[Slug(save.From)]; !ok {
			return Bundle{}, marked{fmt.Sprintf("No bundle named %s exists, so nothing was renamed. /bundles lists your bundles.",
				strs.Typed(strings.TrimSpace(save.From))), fs.ErrNotExist}
		}
		if len(save.Skills) == 0 {
			save.Skills, save.Description, save.Instruction = from.Skills, from.Description, from.Instruction
		}
	}
	var members []string
	for _, skill := range save.Skills {
		if skill = strings.TrimSpace(skill); skill != "" {
			members = append(members, skill)
		}
	}
	if len(members) == 0 {
		return Bundle{}, marked{"A bundle needs at least one skill.", fs.ErrInvalid}
	}
	// The bundle goes into the file that already has its slash command, or into a new file named after the command.
	path := filepath.Join(s.BundlesDir(), slug+".yaml")
	holder, held := bundles[slug]
	if held {
		path = holder.Path
	}
	// A rename that keeps its file, because the slash command stays or the old file already has the new command's name, is a save in
	// place.
	inPlace := renaming && sameFile(path, from.Path)
	if inPlace {
		path = from.Path
	}
	if !inPlace && !save.Overwrite {
		switch {
		case held:
			return Bundle{}, marked{fmt.Sprintf("Bundle %s already uses /%s. Choose another name.", holder.Name, slug), fs.ErrExist}
		case fsx.Lexists(path):
			return Bundle{}, marked{fmt.Sprintf("%s is already in the bundles folder, so /%s cannot be saved there. Choose another name.",
				path, slug), fs.ErrExist}
		}
	}
	description := strings.TrimSpace(save.Description)
	for _, plain := range []int{len(members), len(holder.Skills), len(from.Skills)} {
		if plain > 0 && description == plainDescription(plain) {
			description = ""
		}
	}
	data, err := yaml.Marshal(struct {
		Name        string   `yaml:"name"`
		Skills      []string `yaml:"skills"`
		Description string   `yaml:"description,omitempty"`
		Instruction string   `yaml:"instruction,omitempty"`
	}{name, members, description, strings.TrimSpace(save.Instruction)})
	if err != nil {
		return Bundle{}, err
	}
	// The old content at path, put back when the rename cannot finish.
	replaced, readErr := os.ReadFile(path)
	err = fsx.Replace(path, data, 0o644)
	drop(kept, &kept.bundles, path)
	if err != nil {
		return Bundle{}, fmt.Errorf("Failed to save the bundle /%s to %s: %s", slug, path, strs.Sentence(err.Error()))
	}
	if renaming && !inPlace {
		if err := fsx.Retry(func() error { return os.Remove(from.Path) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
			drop(kept, &kept.bundles, from.Path)
			var undo error
			if readErr == nil {
				undo = fsx.Replace(path, replaced, 0o644)
			} else {
				undo = fsx.Retry(func() error { return os.Remove(path) })
			}
			drop(kept, &kept.bundles, path)
			if undo != nil {
				return Bundle{}, fmt.Errorf("Failed to remove /%s after saving it as /%s, and failed to undo the save, so both bundles "+
					"exist: %s %s", from.Slug, slug, strs.Sentence(err.Error()), strs.Sentence(undo.Error()))
			}
			return Bundle{}, fmt.Errorf("Failed to remove /%s after saving it as /%s, so the rename was undone and /%s is unchanged: %s",
				from.Slug, slug, from.Slug, strs.Sentence(err.Error()))
		}
		drop(kept, &kept.bundles, from.Path)
	}
	saved, ok, err := readBundle(path)
	switch {
	case err != nil:
		return Bundle{}, err
	case !ok:
		return Bundle{}, fmt.Errorf("The bundle saved to %s could not be read back.", path)
	}
	return saved, nil
}

// DeleteBundle removes a bundle, given by its name or its slash command, while it holds the bundles folder's lock, and returns the
// removed file's path. A missing bundle is fs.ErrNotExist.
func (s *Scope) DeleteBundle(ctx context.Context, name string) (string, error) {
	if Slug(name) == "" {
		return "", marked{fmt.Sprintf("No bundle named %s exists. /bundles lists your bundles.", strs.Typed(strings.TrimSpace(name))),
			fs.ErrNotExist}
	}
	release, err := s.holdBundles(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	bundle, ok, err := s.Bundle(name)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", marked{fmt.Sprintf("No bundle named %s exists. /bundles lists your bundles.", strs.Typed(strings.TrimSpace(name))),
			fs.ErrNotExist}
	}
	err = fsx.Retry(func() error { return os.Remove(bundle.Path) })
	drop(kept, &kept.bundles, bundle.Path)
	if err != nil {
		return "", fmt.Errorf("Failed to delete the bundle file %s: %s", bundle.Path, strs.Sentence(err.Error()))
	}
	return bundle.Path, nil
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
