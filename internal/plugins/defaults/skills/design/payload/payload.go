// Package payload embeds the upstream design skill packs (EGM, Hallmark, Impeccable) and materializes them to disk.
package payload

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Embedded archive of upstream design packs.
//
//go:embed payload.tar.zst
var archive []byte

// Files exposes the embedded payload archive as an fs.FS, made on first use.
var Files = sync.OnceValue(func() fs.FS { return skills.Archive(archive) })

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
	return fs.ReadFile(Files(), rel)
}

// Under returns sorted file paths under prefix in the embedded archive.
func Under(prefix string) []string {
	var out []string
	fs.WalkDir(Files(), prefix, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// Digest returns a 16-character hex digest that names the materialized tree after the layout version and the content of the embedded
// archive. The content is told apart by the archive's content mark, its size and checksums computed once without decoding, which is all
// a cache folder name needs. Only a tree being materialized asks for it.
var Digest = sync.OnceValue(func() string {
	mark, _ := skills.ArchiveMark(Files())
	sum := sha256.Sum256([]byte(layout + "\x00" + mark))
	return hex.EncodeToString(sum[:])[:16]
})

// file stores file contents and permissions.
type file struct {
	data []byte
	mode fs.FileMode
}

// Lock file suffix for active readers, the cache folder's sweep lock, and expiration age for abandoned temp folders.
const (
	serving  = ".serving"
	sweeping = ".sweep.lock"
	stale    = time.Hour
)

// sweepWait bounds how long taking a serving lock or sweeping waits for another process that holds the cache folder's sweep lock.
const sweepWait = 10 * time.Second

// Folder returns the design pack cache folder for cfg.
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.Dir(), filepath.FromSlash(Cache))
}

// Trees materializes the design pack tree for one process and keeps the serving lock that protects the tree from other processes'
// sweeps while the process lives. It also answers what listings need from the payload once per process.
type Trees struct {
	mu sync.Mutex
	// Trees written or found complete, by folder
	made map[string]*Tree
	// Serving lock this process holds, by cache folder
	held map[string]*os.File
	// Guards the answers below apart from mu, so a listing never waits on a tree being written
	memo sync.Mutex
	// Impeccable description and /impeccable argument hint with the error reading them, once read
	usage *said
	// EGM, Hallmark and Impeccable plugin manifests, once read
	manifests *[3]Manifest
}

// said holds an answer read from the payload along with the error reading it.
type said struct {
	text [2]string
	err  error
}

// reader returns a function that reads a manifest or Impeccable source file without decoding the embedded archive when it can: from the
// payload folder of the complete tree on disk for the current Digest, where materializing wrote the archive's files byte for byte and no
// pack script writes these files. Without a complete tree, or for a copy that cannot be read, it reads the archive. It never writes or
// locks anything.
func (c *Trees) reader(cfg *config.Config) func(rel string) ([]byte, error) {
	t := &Tree{Root: filepath.Join(Folder(cfg), Digest())}
	if !fsx.IsFile(filepath.Join(t.Root, complete)) {
		return File
	}
	return func(rel string) ([]byte, error) {
		if data, err := os.ReadFile(t.Payload(rel)); err == nil {
			return data, nil
		}
		return File(rel)
	}
}

// Usage returns the Impeccable skill description and /impeccable argument hint, read once per process through reader, so the slash
// listing a window makes as it opens does not decode the embedded archive while a pack tree is on disk.
func (c *Trees) Usage(cfg *config.Config) (string, string, error) {
	c.memo.Lock()
	defer c.memo.Unlock()
	if c.usage == nil {
		text, err := usageOf(c.reader(cfg))
		c.usage = &said{text: text, err: err}
	}
	return c.usage.text[0], c.usage.text[1], c.usage.err
}

// Manifests returns the EGM, Hallmark and Impeccable plugin manifests, read once per process through reader. A manifest that cannot be
// read or parsed is left empty.
func (c *Trees) Manifests(cfg *config.Config) (egm, hallmark, impeccable Manifest) {
	c.memo.Lock()
	defer c.memo.Unlock()
	if c.manifests == nil {
		read := c.reader(cfg)
		fromEGM, _ := Goldfish(read)
		fromHallmark, _ := Hallmark(read)
		fromImpeccable, _ := Impeccable(read)
		c.manifests = &[3]Manifest{fromEGM, fromHallmark, fromImpeccable}
	}
	return c.manifests[0], c.manifests[1], c.manifests[2]
}

// Materialize writes the design pack tree for the current Digest if missing after taking a serving lock on it. The first time in the
// process, and whenever the tree has to be found or written again, it also cleans up unlocked caches and stale temporary folders. Only a
// caller that needs the tree on disk calls it, so a process that never uses the packs never touches the cache folder.
func (c *Trees) Materialize(cfg *config.Config) (*Tree, error) {
	root := Folder(cfg)
	digest := Digest()
	dir := filepath.Join(root, digest)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold(root, digest)
	if t, ok := c.made[dir]; ok && fsx.IsFile(filepath.Join(dir, complete)) {
		return t, nil
	}
	t := &Tree{Root: dir}
	if !fsx.IsFile(filepath.Join(dir, complete)) {
		if err := write(t); err != nil {
			return nil, err
		}
	}
	if c.made == nil {
		c.made = map[string]*Tree{}
	}
	c.made[dir] = t
	c.sweep(root, digest)
	return t, nil
}

// hold acquires a serving lock file for digest so concurrent processes do not delete the active cache. The lock is created under the
// cache folder's sweep lock, so another process's sweep either sees it or finishes before the tree is checked. When the sweep lock cannot
// be taken the serving lock is created without it, and any sweep that cannot take the sweep lock is skipped.
func (c *Trees) hold(root, digest string) {
	if c.held[root] != nil || os.MkdirAll(root, 0o700) != nil {
		return
	}
	if unlock, err := fsx.Lock(context.Background(), filepath.Join(root, sweeping), sweepWait); err == nil {
		defer unlock()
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
				if c.held == nil {
					c.held = map[string]*os.File{}
				}
				c.held[root] = locked
				return
			}
		}
		locked.Close()
	}
}

// sweep removes stale lock files, unlocked caches for other digests, and abandoned temporary folders under the cache folder's sweep lock.
// A sweep that cannot take that lock is skipped, since a serving lock another process takes meanwhile could go unseen.
func (c *Trees) sweep(root, digest string) {
	unlock, err := fsx.Lock(context.Background(), filepath.Join(root, sweeping), sweepWait)
	if err != nil {
		return
	}
	defer unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	own := ""
	if f := c.held[root]; f != nil {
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
	// The files reach the disk as one batch, then the completion stamp, then the rename, so a crash leaves no tree or a complete one and
	// the stamp never vouches for files the disk does not hold. A temporary folder a crash leaves is swept like any other.
	b := fsx.NewBatch(tmp)
	for _, name := range names {
		target := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			b.Drop("")
			return err
		}
		if err := b.Write(target, files[name].data, files[name].mode); err != nil {
			b.Drop("")
			return err
		}
	}
	if err := b.Commit(context.Background()); err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(tmp, complete), []byte(filepath.Base(t.Root)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, t.Root); err != nil {
		if fsx.IsFile(filepath.Join(t.Root, complete)) {
			// Another process put a complete tree in place first.
			return nil
		}
		return err
	}
	return fsx.Durable(context.Background(), "", []string{t.Root})
}

// tree builds the full file map for the embedded payload and generated EGM and Impeccable layouts.
func tree(t *Tree) (map[string]file, error) {
	files := map[string]file{}
	err := fs.WalkDir(Files(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(Files(), p)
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
