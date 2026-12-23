// Package skills exposes skill directories shipped by enabled profile extensions.
package skills

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type sources struct {
	host *extensions.Extensions
}

func Register(registry *skills.Registry, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "skill folder", Spec: &protocolv1.Skills{}}}})
	registry.Register(sources{host: kinds.Host()})
}

// Ships reports that extension skill folders are only ever namespaced, so a lookup of seeded or offered skills, such as the sync on every
// start, never reads extension state or lists their folders.
func (sources) Ships(kind skills.Kind) bool {
	return kind == skills.Namespaced
}

// Sources returns skill directories from manifest declarations and running extensions for the profile.
func (s sources) Sources(cfg *config.Config) []skills.Source {
	var out []skills.Source
	for _, e := range s.host.Active(cfg) {
		dirs := slices.Clone([]string(e.Manifest.Skills))
		if guest, ok := s.host.Runs(cfg.Profile(), e.Name); ok {
			for _, item := range extensions.Specs[protocolv1.Skills](guest) {
				dirs = append(dirs, item.Spec.GetDir())
			}
		}
		seen := map[string]bool{}
		for _, dir := range dirs {
			root := filepath.Join(e.Dir, filepath.FromSlash(strings.Trim(dir, "/")))
			if seen[root] || !fsx.Below(root, e.Dir) || !fsx.IsDir(root) {
				continue
			}
			seen[root] = true
			out = append(out, skills.Source{Name: e.Name, Kind: skills.Namespaced, Files: categories(root), Dir: root})
		}
	}
	return out
}

// categories returns an fs.FS rooted at the category level, wrapping a flat skill directory as its own category.
func categories(root string) fs.FS {
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		if entry.IsDir() && fsx.IsFile(filepath.Join(root, entry.Name(), "SKILL.md")) {
			return only{inner: os.DirFS(filepath.Dir(root)), name: filepath.Base(root)}
		}
	}
	return os.DirFS(root)
}

// only wraps an fs.FS to expose a single named subdirectory.
type only struct {
	inner fs.FS
	name  string
}

func (o only) allowed(name string) bool {
	return name == "." || name == o.name || strings.HasPrefix(name, o.name+"/")
}

func (o only) Open(name string) (fs.File, error) {
	if !o.allowed(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return o.inner.Open(name)
}

func (o only) ReadDir(name string) ([]fs.DirEntry, error) {
	if !o.allowed(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := fs.ReadDir(o.inner, name)
	if name == "." {
		entries = slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return e.Name() != o.name })
	}
	return entries, err
}
