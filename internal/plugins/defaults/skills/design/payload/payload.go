// The three upstream design projects icebath carries, Google's Elephant-Goldfish Model, Nutlope's Hallmark and Paul Bakaus's Impeccable,
// as alpha packed them, and the tree written from them to disk: the projects as they are, and the layout of the skills icebath serves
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

// The projects, one folder each, packed with their modes: alpha's payload.tar.zst as it is
//
//go:embed payload.tar.zst
var archive []byte

// The projects as files
var Files = skills.Archive(archive)

// Version of the layout written beside the projects, raised whenever its shape changes
const layout = "1"

// Folder of the settings folder the trees are written under, and the mark a tree is whole
const (
	Cache    = "cache/design"
	complete = ".complete"
)

// A tree written to disk: the projects under payload, the skills icebath serves under host
type Tree struct {
	Root string
}

// Path of a file of the projects, given below their folder
func (t *Tree) Payload(rel string) string {
	return filepath.Join(t.Root, "payload", filepath.FromSlash(rel))
}

// Path of a file of the layout icebath serves, given below its folder
func (t *Tree) Host(rel string) string {
	return filepath.Join(t.Root, "host", filepath.FromSlash(rel))
}

// Bytes of a file of the projects
func File(rel string) ([]byte, error) {
	return fs.ReadFile(Files, rel)
}

// Files of the projects below a folder, sorted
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

// Sixteen hex digits naming the archive and the layout, the folder a tree is written in; summed once, the archive being megabytes
var Digest = sync.OnceValue(func() string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%s\x00", layout)
	sum.Write(archive)
	return hex.EncodeToString(sum.Sum(nil))[:16]
})

// A file of a tree: its bytes and its permission bits
type file struct {
	data []byte
	mode fs.FileMode
}

// Ending of the lock files a process keeps locked for as long as it serves a tree, one each, named for the tree's digest; and the age
// past which the folder of a write of this digest that never finished goes, a write taking seconds
const (
	serving = ".serving"
	stale   = time.Hour
)

var (
	mu   sync.Mutex
	made = map[string]*Tree{}
	// The lock file this process holds in each folder of trees
	held = map[string]*os.File{}
)

// Folder of the trees of the settings folder of the settings
func Folder(cfg *config.Config) string {
	return filepath.Join(cfg.Dir(), filepath.FromSlash(Cache))
}

// The tree of the settings folder, written once for the digest: in a folder beside it renamed into place once whole, a tree another
// process wrote meanwhile kept. What no running process serves is taken out: the trees of other digests no process holds, so an icebath
// carrying other packs never takes out the tree another serves while both run, and the folders of writes that never finished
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

// Keeps a lock file of the digest locked in the folder for as long as this process runs, taken before its tree is written, so no other
// process takes out the tree or the write. One another process's sweep took out just as this one locked it is made again; when none can be
// held the tree is served all the same, and the next call tries again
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

// Takes out of the folder what no running process serves: the lock files of processes that ended, the trees of other digests no process
// holds a lock file of, the folders of their writes, and those of writes of this digest left long ago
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

// Takes out a lock file no process holds, while holding it where the system allows, so a process locking it meanwhile finds it gone and
// makes another; false while a process holds it, or when it can't be told
func release(path string) bool {
	f, free, err := fsx.OpenLocked(path, false)
	if err != nil || !free {
		return false
	}
	if os.Remove(path) == nil {
		f.Close()
		return true
	}
	// Windows takes out no file open, and one another process opened meanwhile to lock it stays
	f.Close()
	return os.Remove(path) == nil
}

// Whether the folder was last changed longer ago than a write takes
func old(entry fs.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && time.Since(info.ModTime()) > stale
}

// Writes the tree in a folder of its own beside it, then renames that into place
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

// Every file of the tree by its slash path below it: the projects, then the layouts of EGM and Impeccable built from them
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

// Name, version, description, licence and home of a project as its plugin manifest says them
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
