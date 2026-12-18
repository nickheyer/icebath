package skills

import (
	"archive/tar"
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Archive returns a read-only FS over a zstd-compressed skill tree tar.
// Executable permissions and nested project files like go.mod are preserved; decoded on first use.
func Archive(data []byte) fs.FS {
	a := &archive{load: sync.OnceValues(func() (*tree, error) { return decodeArchive(data) })}
	a.paths = sync.OnceValue(func() []string { return walkPaths(a, ".") })
	a.skills = sync.OnceValue(func() []treeSkill { return readTreeSkills(a) })
	a.mark = sync.OnceValue(func() string {
		return fmt.Sprintf("%d:%08x:%08x", len(data), crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)), crc32.ChecksumIEEE(data))
	})
	return a
}

// ArchiveMark returns the content mark of an archive made by Archive: the size and two independent checksums of its compressed bytes,
// computed once without decoding. It reports false for any other fs.FS.
func ArchiveMark(files fs.FS) (string, bool) {
	if a, ok := files.(*archive); ok {
		return a.mark(), true
	}
	return "", false
}

type archive struct {
	load func() (*tree, error)
	// Every path of the tree in the order treePaths gives, listed once
	paths func() []string
	// Cached skills in path order, populated once.
	skills func() []treeSkill
	// Digests of folders of the tree, each computed once, keyed by digestKey
	digests sync.Map
	// Size and two independent 32-bit checksums of the compressed bytes, computed once without decoding. Two different archives match on
	// all three only by a chance near one in 2^64, and both checksums run on processor instructions where the platform has them
	mark func() string
}

// under returns the paths below dir in the order treePaths gives, as a window of the full list that callers only read. The paths below
// one folder lie together in that order, right after the folder itself, since paths compare folder by folder.
func (a *archive) under(dir string) []string {
	all := a.paths()
	if dir == "." {
		return all[:len(all):len(all)]
	}
	if !fs.ValidPath(dir) {
		return nil
	}
	start, found := slices.BinarySearchFunc(all, strings.Split(dir, "/"), func(p string, parts []string) int {
		return slices.Compare(strings.Split(p, "/"), parts)
	})
	if found {
		start++
	}
	end := start
	for end < len(all) && strings.HasPrefix(all[end], dir+"/") {
		end++
	}
	return all[start:end:end]
}

// digestKey keys a folder's digest by the folder and whether runtime caches count.
type digestKey struct {
	dir     string
	runtime bool
}

// digested is a folder digest and whether every file of the folder could be read.
type digested struct {
	digest string
	whole  bool
}

// digest returns what hashTree returns for dir, computing it once per folder and runtime flag. The archive never changes, so the first
// answer holds for the life of the process.
func (a *archive) digest(dir string, runtime bool) (string, bool) {
	key := digestKey{dir: dir, runtime: runtime}
	if known, ok := a.digests.Load(key); ok {
		d := known.(digested)
		return d.digest, d.whole
	}
	digest, whole := hashTree(a, dir, runtime)
	a.digests.Store(key, digested{digest: digest, whole: whole})
	return digest, whole
}

type tree struct {
	files map[string]*archived
	dirs  map[string][]fs.DirEntry
}

type archived struct {
	name string
	data []byte
	mode fs.FileMode
}

func decodeArchive(data []byte) (*tree, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	raw, err := decoder.DecodeAll(data, nil)
	if err != nil {
		return nil, err
	}
	t := &tree{files: map[string]*archived{}, dirs: map[string][]fs.DirEntry{}}
	children := map[string]map[string]fs.DirEntry{".": {}}
	reader := tar.NewReader(bytes.NewReader(raw))
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg || !fs.ValidPath(header.Name) || header.Name == "." {
			return nil, fmt.Errorf("archive entry %q is not a valid regular file", header.Name)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		file := &archived{name: header.Name, data: body, mode: fs.FileMode(header.Mode).Perm()}
		t.files[header.Name] = file
		var child fs.DirEntry = entry{name: path.Base(header.Name), file: file}
		for dir := path.Dir(header.Name); ; dir = path.Dir(dir) {
			if children[dir] == nil {
				children[dir] = map[string]fs.DirEntry{}
			}
			children[dir][child.Name()] = child
			if dir == "." {
				break
			}
			child = entry{name: path.Base(dir)}
		}
	}
	for dir, entries := range children {
		list := make([]fs.DirEntry, 0, len(entries))
		for _, e := range entries {
			list = append(list, e)
		}
		slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		t.dirs[dir] = list
	}
	return t, nil
}

func (a *archive) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	t, err := a.load()
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	if file, ok := t.files[name]; ok {
		return &openFile{archived: file, reader: bytes.NewReader(file.data)}, nil
	}
	if entries, ok := t.dirs[name]; ok {
		return &openDir{name: name, entries: entries}, nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

// entry represents a directory entry in the archive: a file when file != nil, or a directory.
type entry struct {
	name string
	file *archived
}

func (e entry) Name() string               { return e.name }
func (e entry) IsDir() bool                { return e.file == nil }
func (e entry) Type() fs.FileMode          { return e.info().Mode().Type() }
func (e entry) Info() (fs.FileInfo, error) { return e.info(), nil }

func (e entry) info() info {
	if e.file == nil {
		return info{name: e.name, mode: fs.ModeDir | 0o755}
	}
	return info{name: e.name, size: int64(len(e.file.data)), mode: e.file.mode}
}

type info struct {
	name string
	size int64
	mode fs.FileMode
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return i.size }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return nil }

type openFile struct {
	*archived
	reader *bytes.Reader
}

func (f *openFile) Stat() (fs.FileInfo, error) {
	return info{name: path.Base(f.name), size: int64(len(f.data)), mode: f.mode}, nil
}
func (f *openFile) Read(p []byte) (int, error) { return f.reader.Read(p) }
func (f *openFile) Close() error               { return nil }

type openDir struct {
	name    string
	entries []fs.DirEntry
	read    int
}

func (d *openDir) Stat() (fs.FileInfo, error) {
	return info{name: path.Base(d.name), mode: fs.ModeDir | 0o755}, nil
}
func (d *openDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.name, Err: fs.ErrInvalid}
}
func (d *openDir) Close() error { return nil }

func (d *openDir) ReadDir(n int) ([]fs.DirEntry, error) {
	rest := d.entries[d.read:]
	if n <= 0 {
		d.read = len(d.entries)
		return slices.Clone(rest), nil
	}
	if len(rest) == 0 {
		return nil, io.EOF
	}
	rest = rest[:min(n, len(rest))]
	d.read += len(rest)
	return slices.Clone(rest), nil
}
