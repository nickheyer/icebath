package backup

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// source abstracts reading members from either a zip archive or a snapshot directory.
type source interface {
	// open opens a metadata file in the source (such as the manifest or signature) by backup path.
	open(name string) (io.ReadCloser, error)
	// member opens the entry described by e, rejecting entries if their stored size does not match
	// the manifest before reading. Callers should also cap reads with bounded.
	member(e Entry) (io.ReadCloser, error)
	// names lists all entries present in the source, including manifest and signature files.
	names() []string
	close() error
}

// zipped reads backup members from a zip archive.
type zipped struct {
	file  *zip.ReadCloser
	files map[string]*zip.File
}

func (z *zipped) open(name string) (io.ReadCloser, error) {
	f, ok := z.files[name]
	if !ok {
		return nil, fmt.Errorf("Archive does not contain %s.", Shown(name))
	}
	return f.Open()
}

func (z *zipped) member(e Entry) (io.ReadCloser, error) {
	f, ok := z.files[e.Name]
	if !ok {
		return nil, fmt.Errorf("Archive does not contain %s.", Shown(e.Name))
	}
	if held := e.held(); held < 0 || f.UncompressedSize64 != uint64(held) {
		return nil, &missized{name: e.Name}
	}
	return f.Open()
}

// held returns the expected payload size in bytes: the manifest size for regular files,
// or the link target length for symlinks (which store a stated size of zero).
func (e Entry) held() int64 {
	if e.Link != "" {
		return int64(len(e.Link))
	}
	return e.Size
}

// missized reports an entry when its stored or decompressed size does not match the backup manifest.
// Restore space checks rely on manifest sizes, so mismatched members are rejected without reading further.
type missized struct {
	name string
}

func (m *missized) Error() string {
	return Shown(m.name) + " does not match the size recorded in the backup manifest."
}

// bounded wraps r to read at most one byte past e.held(). over reports whether that extra byte
// was reached, indicating an oversized stream that callers should reject.
func bounded(r io.Reader, e Entry) (limited io.Reader, over func() bool) {
	capped := &io.LimitedReader{R: r, N: max(e.held(), 0) + 1}
	return capped, func() bool { return capped.N == 0 }
}

func (z *zipped) names() []string {
	out := make([]string, 0, len(z.files))
	for name := range z.files {
		out = append(out, name)
	}
	return out
}

func (z *zipped) close() error {
	return z.file.Close()
}

// folder reads backup members from an uncompressed snapshot directory.
type folder struct {
	dir string
}

func (f folder) open(name string) (io.ReadCloser, error) {
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return nil, fmt.Errorf("Snapshot path %s escapes the snapshot directory.", Shown(name))
	}
	return os.Open(filepath.Join(f.dir, filepath.FromSlash(name)))
}

func (f folder) member(e Entry) (io.ReadCloser, error) {
	if !filepath.IsLocal(filepath.FromSlash(e.Name)) {
		return nil, fmt.Errorf("Snapshot path %s escapes the snapshot directory.", Shown(e.Name))
	}
	at := f.path(e.Name)
	info, err := os.Lstat(at)
	switch {
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("Snapshot member %s is not a file.", Shown(e.Name))
	case info.Size() != e.held():
		return nil, &missized{name: e.Name}
	}
	return os.Open(at)
}

// path resolves a relative backup member name inside the snapshot directory.
func (f folder) path(name string) string {
	return filepath.Join(f.dir, filepath.FromSlash(name))
}

func (f folder) names() []string {
	var out []string
	filepath.WalkDir(f.dir, func(at string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if rel, err := filepath.Rel(f.dir, at); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return out
}

func (folder) close() error {
	return nil
}

// openSource opens a backup zip archive or snapshot directory at path.
func openSource(path string) (source, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("Backup not found at %s.", Shown(path))
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return folder{dir: path}, nil
	}
	file, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid backup archive: %s.", Shown(path), Shown(strings.TrimSuffix(err.Error(), ".")))
	}
	z := &zipped{file: file, files: map[string]*zip.File{}}
	for _, f := range file.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		if _, dup := z.files[f.Name]; dup {
			file.Close()
			return nil, fmt.Errorf("%s contains duplicate member %q.", path, f.Name)
		}
		z.files[f.Name] = f
	}
	return z, nil
}

// readAll reads up to limit bytes from member name, failing if the member exceeds limit.
func readAll(src source, name string, limit int64) ([]byte, error) {
	r, err := src.open(name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("Backup member %s exceeds maximum allowed size.", Shown(name))
	}
	return data, nil
}

// manifestLimit caps manifest reads at 256 MiB.
const manifestLimit = 256 << 20

// read parses and verifies the manifest and optional signature from src.
func (b *Backup) read(src source) (*Manifest, Signer, error) {
	data, err := readAll(src, manifestName, manifestLimit)
	if err != nil {
		return nil, Unsigned, errors.New("Not an icebath backup: missing manifest.")
	}
	signature, err := readAll(src, signatureName, 4096)
	if err != nil {
		signature = nil
	}
	return b.unseal(data, signature)
}
