package skills

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// namespaceName matches valid plugin namespace and skill folder names.
var namespaceName = lazyRegexp(`^[a-zA-Z0-9_-]+$`)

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

// served returns the on-disk directory for a namespaced source, materializing embedded FS sources under config. An embedded archive is
// told apart by its content mark, which costs no read of its files, and any other tree by a digest of everything in it.
func (s *Scope) served(source Source) (string, error) {
	if source.Dir != "" {
		return source.Dir, nil
	}
	dir := filepath.Join(s.Config.Dir(), "plugin-skills", source.Name)
	digest, marked := ArchiveMark(source.Files)
	if !marked {
		var err error
		if digest, err = fsx.TreeDigest(source.Files, nil); err != nil {
			return "", err
		}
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
		// The stamp vouches for the copy, so it is written only once every copied file is on the disk. A crash before that leaves no
		// stamp, and the next call copies the tree again.
		b := fsx.NewBatch(dir)
		if _, err := copyTree(source.Files, ".", dir, false, false, b); err != nil {
			b.Drop("")
			return "", err
		}
		if err := b.Commit(context.Background()); err != nil {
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
	named := namespaceName()
	for _, source := range s.registry.kind(s.Config, Namespaced) {
		if !named.MatchString(source.Name) {
			continue
		}
		dir, err := s.served(source)
		if err != nil {
			continue
		}
		for _, skillMD := range skillFiles(dir) {
			bare := filepath.Base(filepath.Dir(skillMD))
			if filepath.Dir(skillMD) == dir || !named.MatchString(bare) {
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

// copyTree copies a source directory tree to dest, preserving executable permissions and skipping runtime caches. Every file is staged
// in b, which the caller commits before it writes anything that vouches for the copy, and every folder made is added to b. It reports
// whether it made dest, which a caller removes again when the copy fails: a dest made by copyTree holds nothing of anyone else's.
func copyTree(files fs.FS, dir, dest string, existing, keep bool, b *fsx.Batch) (bool, error) {
	made := false
	if existing {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return false, err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return false, err
		}
		if err := os.Mkdir(dest, 0o755); err != nil {
			return false, err
		}
		made = true
	}
	b.Add(dest)
	return made, fs.WalkDir(files, dir, func(p string, d fs.DirEntry, err error) error {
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
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			b.Add(target)
			return nil
		}
		if keep && fsx.Lexists(target) {
			return nil
		}
		return copyFile(files, p, target, b)
	})
}

// copyFile stages a single file from files for target in b, preserving executable permissions.
func copyFile(files fs.FS, p, target string, b *fsx.Batch) error {
	data, err := fs.ReadFile(files, p)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := fs.Stat(files, p); err == nil && info.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	return b.Write(target, data, mode)
}

// mirror copies the real folder src to dest, which must not exist yet, keeping each symbolic link or junction a link to the same
// target. No link is followed, so a link to a file outside the skill never brings that file's content into the copy, and a skill that
// is itself a link is copied as the link. Regular files keep their permission bits and modification time; sockets, devices and pipes
// are left out. A copy that fails removes what it wrote. With a batch, every file is staged in it and every folder and link added to
// it, so the copy reaches the disk when the caller commits the batch, and without one the copy is written for this process to read and
// left for the system to write out.
func mirror(src, dest string, b *fsx.Batch) error {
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
		case d.Type().IsRegular() && b != nil:
			err = b.Copy(p, target)
		case d.Type().IsRegular():
			err = fsx.Copy(p, target)
		}
		if err == nil && b != nil && !d.Type().IsRegular() {
			b.Add(target)
		}
		// The walk writes dest itself first, and a dest that already existed fails there, so only a dest this call made is removed.
		made = made || err == nil && rel == "."
		return err
	})
	if err != nil && made {
		if b != nil {
			b.Drop(dest)
		}
		os.RemoveAll(dest)
	}
	return err
}

// runtimeDir reports whether name is a Python or tooling cache directory excluded when copying or hashing skills.
func runtimeDir(name string) bool {
	return name == "__pycache__" || name == ".pytest_cache" || name == ".mypy_cache" || name == ".ruff_cache"
}

// runtimeCache reports whether p is a runtime cache directory or compiled Python bytecode file.
func runtimeCache(files fs.FS, p, skillDir string) bool {
	rel := strings.TrimPrefix(strings.TrimPrefix(p, skillDir), "/")
	if skillDir == "." {
		rel = p
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		if runtimeDir(part) {
			return true
		}
	}
	name := path.Base(p)
	if runtimeDir(name) {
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
