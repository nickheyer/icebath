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
	// open opens a member by its backup path.
	open(name string) (io.ReadCloser, error)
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
		return nil, fmt.Errorf("Archive does not contain %s.", name)
	}
	return f.Open()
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
		return nil, fmt.Errorf("Snapshot path %s escapes the snapshot directory.", name)
	}
	return os.Open(filepath.Join(f.dir, filepath.FromSlash(name)))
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
		return nil, fmt.Errorf("Backup not found at %s.", path)
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return folder{dir: path}, nil
	}
	file, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid backup archive: %s.", path, strings.TrimSuffix(err.Error(), "."))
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
		return nil, fmt.Errorf("Backup member %s exceeds maximum allowed size.", name)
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
