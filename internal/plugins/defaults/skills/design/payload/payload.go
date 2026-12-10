// Package payload embeds the upstream design skill packs (EGM, Hallmark, Impeccable) and materializes them to disk.
package payload

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Embedded archive of upstream design packs.
//
//go:embed payload.tar.zst
var archive []byte

// Files exposes the embedded payload archive as an fs.FS.
var Files = skills.Archive(archive)

// Layout version incremented when the materialized tree structure changes.
const layout = "1"

// Cache subfolder under the config folder and the completion marker filename.
const (
	Cache    = "cache/design"
	complete = ".complete"
)

// Tree represents a materialized design packs folder on disk.
type Tree struct {
	Root string
}

// Payload returns the path to a file under payload/.
func (t *Tree) Payload(rel string) string {
	return filepath.Join(t.Root, "payload", filepath.FromSlash(rel))
}

// Host returns the path to a file under host/.
func (t *Tree) Host(rel string) string {
	return filepath.Join(t.Root, "host", filepath.FromSlash(rel))
}

// File reads a file from the embedded payload archive.
func File(rel string) ([]byte, error) {
	return fs.ReadFile(Files, rel)
}

// Under returns sorted file paths under prefix in the embedded archive.
func Under(prefix string) []string {
	var out []string
	fs.WalkDir(Files, prefix, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// Digest returns a 16-character hex digest of the layout version and embedded archive.
var Digest = sync.OnceValue(func() string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\x00", layout)
	sum.Write(archive)
	return hex.EncodeToString(sum.Sum(nil))[:16]
})

// file stores file contents and permissions.
type file struct {
	data []byte
	mode fs.FileMode
}

// Lock file suffix for active readers and expiration age for abandoned temp folders.
const (
	serving = ".serving"
	stale   = time.Hour
)

var (
	mu   sync.Mutex
	made = map[string]*Tree{}
	// Active lock files acquired by this process per cache root.
	held = map[string]*os.File{}
)

// Folder returns the design pack cache folder for cfg.
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.Dir(), filepath.FromSlash(Cache))
}

// Materialize writes the design pack tree for the current Digest if missing, acquires a serving lock, and cleans up unlocked caches and
// stale temporary folders.
func Materialize(cfg *config.Config) (*Tree, error) {
	root := Folder(cfg)
	digest := Digest()
	dir := filepath.Join(root, digest)
	mu.Lock()
	defer mu.Unlock()
	hold(root, digest)
	if t, ok := made[dir]; ok && fsx.IsFile(filepath.Join(dir, complete)) {
		return t, nil
	}
	t := &Tree{Root: dir}
	if !fsx.IsFile(filepath.Join(dir, complete)) {
		if err := write(t); err != nil {
			return nil, err
		}
	}
	made[dir] = t
	sweep(root, digest)
	return t, nil
}

// hold acquires a serving lock file for digest so concurrent processes do not delete the active cache.
func hold(root, digest string) {
	if held[root] != nil || os.MkdirAll(root, 0o700) != nil {
		return
	}
	for range 5 {
		f, err := os.CreateTemp(root, digest+".*"+serving)
		if err != nil {
			return
		}
		name := f.Name()
		f.Close()
		locked, ok, err := fsx.OpenLocked(name, false)
		if err != nil {
			return
		}
		if !ok {
			continue
		}
		if mine, err := locked.Stat(); err == nil {
			if there, err := os.Stat(name); err == nil && os.SameFile(mine, there) {
				held[root] = locked
				return
			}
		}
		locked.Close()
	}
}

// sweep removes stale lock files, unlocked caches for other digests, and abandoned temporary folders.
func sweep(root, digest string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	own := ""
	if f := held[root]; f != nil {
		own = filepath.Base(f.Name())
	}
	served := map[string]bool{digest: true}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, serving) || name == own {
			continue
		}
		if of, _, _ := strings.Cut(name, "."); !release(filepath.Join(root, name)) {
			served[of] = true
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		of, _, writing := strings.Cut(name, ".tmp-")
		if !entry.IsDir() || served[of] && !(writing && of == digest && old(entry)) {
			continue
		}
		os.RemoveAll(filepath.Join(root, name))
	}
}

// release deletes an unlocked lock file; returns false if another process owns it.
func release(path string) bool {
	f, free, err := fsx.OpenLocked(path, false)
	if err != nil || !free {
		return false
	}
	if os.Remove(path) == nil {
		f.Close()
		return true
	}
	// Windows prevents deleting an open file; close first, then remove.
	f.Close()
	return os.Remove(path) == nil
}

// old reports whether entry was modified more than stale ago.
func old(entry fs.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && time.Since(info.ModTime()) > stale
}

// write writes the materialized tree to a temporary folder and renames it into place.
func write(t *Tree) error {
	files, err := tree(t)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.Root), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(t.Root), filepath.Base(t.Root)+".tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		target := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, files[name].data, files[name].mode); err != nil {
			return err
		}
		if err := os.Chmod(target, files[name].mode); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, complete), []byte(filepath.Base(t.Root)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, t.Root); err != nil && !fsx.IsFile(filepath.Join(t.Root, complete)) {
		return err
	}
	return nil
}

// tree builds the full file map for the embedded payload and generated EGM and Impeccable layouts.
func tree(t *Tree) (map[string]file, error) {
	files := map[string]file{}
	err := fs.WalkDir(Files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(Files, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[path.Join("payload", p)] = file{data: data, mode: info.Mode().Perm()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, build := range []func(*Tree, map[string]file) error{egmLayout, impeccableLayout} {
		if err := build(t, files); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// Manifest stores metadata parsed from a plugin manifest.
type Manifest struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	License     string `json:"license"`
	Homepage    string `json:"homepage"`
	Author      struct {
		Name string `json:"name"`
	} `json:"author"`
}
