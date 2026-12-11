package skills

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// namespaceName matches valid plugin namespace and skill folder names.
var namespaceName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Plugin represents a skill contributed by a namespaced plugin source.
type Plugin struct {
	// Plugin namespace prefix before the colon.
	Namespace string
	// Skill directory name after the colon.
	Name string
	// Path to SKILL.md on disk.
	Path        string
	Description string
	Frontmatter Frontmatter
}

// Qualified returns the namespace:name identifier.
func (p Plugin) Qualified() string {
	return p.Namespace + ":" + p.Name
}

// served returns the on-disk directory for a namespaced source, materializing embedded FS sources under config.
func (s *Scope) served(source Source) (string, error) {
	if source.Dir != "" {
		return source.Dir, nil
	}
	dir := filepath.Join(s.Config.Dir(), "plugin-skills", source.Name)
	digest, err := fsx.TreeDigest(source.Files, nil)
	if err != nil {
		return "", err
	}
	st := s.registry.shared()
	st.mu.Lock()
	done := st.materialized[source.Name] == digest
	st.mu.Unlock()
	if done && fsx.IsDir(dir) {
		return dir, nil
	}
	stamp := filepath.Join(dir, ".digest")
	if kept, err := os.ReadFile(stamp); err != nil || string(kept) != digest {
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
		if err := copyTree(source.Files, ".", dir, false, false); err != nil {
			return "", err
		}
		if err := fsx.Write(stamp, []byte(digest), 0o644); err != nil {
			return "", err
		}
	}
	st.mu.Lock()
	if st.materialized == nil {
		st.materialized = map[string]string{}
	}
	st.materialized[source.Name] = digest
	st.mu.Unlock()
	return dir, nil
}

// Plugins returns all valid namespaced plugin skills sorted by qualified name, keeping the first source on collisions.
func (s *Scope) Plugins() []Plugin {
	var out []Plugin
	for _, source := range s.registry.kind(s.Config, Namespaced) {
		if !namespaceName.MatchString(source.Name) {
			continue
		}
		dir, err := s.served(source)
		if err != nil {
			continue
		}
		for _, skillMD := range skillFiles(dir) {
			bare := filepath.Base(filepath.Dir(skillMD))
			if filepath.Dir(skillMD) == dir || !namespaceName.MatchString(bare) {
				continue
			}
			file, ok := readSkill(skillMD)
			if !ok {
				continue
			}
			fm := file.fm
			p := Plugin{Namespace: source.Name, Name: bare, Path: skillMD, Description: fm.Description(), Frontmatter: fm}
			if !slices.ContainsFunc(out, func(o Plugin) bool { return o.Qualified() == p.Qualified() }) {
				out = append(out, p)
			}
		}
	}
	slices.SortFunc(out, func(a, b Plugin) int { return strings.Compare(a.Qualified(), b.Qualified()) })
	return out
}

// plugin looks up a namespaced skill by qualified name.
func (s *Scope) plugin(qualified string) (Plugin, bool) {
	for _, p := range s.Plugins() {
		if p.Qualified() == qualified {
			return p, true
		}
	}
	return Plugin{}, false
}

// namespace returns sorted skill names belonging to the named namespace.
func (s *Scope) namespace(name string) []string {
	var out []string
	for _, p := range s.Plugins() {
		if p.Namespace == name {
			out = append(out, p.Name)
		}
	}
	return out
}

// copyTree copies a source directory tree to dest, preserving executable permissions and skipping runtime caches.
func copyTree(files fs.FS, dir, dest string, existing, keep bool) error {
	if existing {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := os.Mkdir(dest, 0o755); err != nil {
			return err
		}
	}
	return fs.WalkDir(files, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
		if dir == "." {
			rel = p
		}
		if rel == "." || rel == "" {
			return nil
		}
		if runtimeCache(files, p, dir) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if keep && fsx.Lexists(target) {
			return nil
		}
		return copyFile(files, p, target)
	})
}

// copyFile writes a single file from files to target, preserving executable permissions.
func copyFile(files fs.FS, p, target string) error {
	data, err := fs.ReadFile(files, p)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := fs.Stat(files, p); err == nil && info.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	return fsx.Write(target, data, mode)
}

// mirror copies the real folder src to dest, which must not exist yet, keeping each symbolic link or junction a link to the same
// target. No link is followed, so a link to a file outside the skill never brings that file's content into the copy, and a skill that
// is itself a link is copied as the link. Regular files keep their permission bits and modification time; sockets, devices and pipes
// are left out. A copy that fails removes what it wrote.
func mirror(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	made := false
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0 || runtime.GOOS == "windows" && d.Type()&fs.ModeIrregular != 0:
			var link string
			if link, err = os.Readlink(p); err == nil {
				err = os.Symlink(link, target)
			}
		case d.IsDir():
			err = os.Mkdir(target, 0o755)
		case d.Type().IsRegular():
			err = fsx.Copy(p, target)
		}
		// The walk writes dest itself first, and a dest that already existed fails there, so only a dest this call made is removed.
		made = made || err == nil && rel == "."
		return err
	})
	if err != nil && made {
		os.RemoveAll(dest)
	}
	return err
}

// runtimeDirs lists Python/tooling cache directories excluded when copying or hashing skills.
var runtimeDirs = map[string]bool{"__pycache__": true, ".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true}

// runtimeCache reports whether p is a runtime cache directory or compiled Python bytecode file.
func runtimeCache(files fs.FS, p, skillDir string) bool {
	rel := strings.TrimPrefix(strings.TrimPrefix(p, skillDir), "/")
	if skillDir == "." {
		rel = p
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		if runtimeDirs[part] {
			return true
		}
	}
	name := path.Base(p)
	if runtimeDirs[name] {
		if info, err := fs.Stat(files, p); err == nil && info.IsDir() {
			return true
		}
	}
	ext := path.Ext(name)
	if ext != ".pyc" && ext != ".pyo" {
		return false
	}
	info, err := fs.Stat(files, strings.TrimSuffix(p, ext)+".py")
	return err == nil && info.Mode().IsRegular()
}
