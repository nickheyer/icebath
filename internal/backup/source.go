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

// What a backup is read from: an archive, or the folder of a snapshot
type source interface {
	// The member of the name
	open(name string) (io.ReadCloser, error)
	// Names of every member, the manifest and its signature among them
	names() []string
	close() error
}

// An archive read from its file
type zipped struct {
	file  *zip.ReadCloser
	files map[string]*zip.File
}

func (z *zipped) open(name string) (io.ReadCloser, error) {
	f, ok := z.files[name]
	if !ok {
		return nil, fmt.Errorf("The archive holds no %s.", name)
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

// The folder of a snapshot
type folder struct {
	dir string
}

func (f folder) open(name string) (io.ReadCloser, error) {
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return nil, fmt.Errorf("The snapshot names %s, which lies outside it.", name)
	}
	return os.Open(filepath.Join(f.dir, filepath.FromSlash(name)))
}

// Where the member of the name lies in the folder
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

// The backup at the path: the folder of a snapshot, or an archive
func openSource(path string) (source, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("There is no backup at %s.", path)
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return folder{dir: path}, nil
	}
	file, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%s is no archive icebath reads: %s.", path, strings.TrimSuffix(err.Error(), "."))
	}
	z := &zipped{file: file, files: map[string]*zip.File{}}
	for _, f := range file.File {
		if !strings.HasSuffix(f.Name, "/") {
			z.files[f.Name] = f
		}
	}
	return z, nil
}

// Reads the whole of a small member, such as the manifest, at most limit bytes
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
		return nil, fmt.Errorf("%s of the backup is larger than any icebath writes.", name)
	}
	return data, nil
}

// Largest manifest read, past any a backup of many files holds
const manifestLimit = 256 << 20

// The manifest of the backup and who signed it; an archive without one is none icebath made
func (b *Backup) read(src source) (*Manifest, Signer, error) {
	data, err := readAll(src, manifestName, manifestLimit)
	if err != nil {
		return nil, Unsigned, errors.New("This is no backup icebath made: it holds no manifest.")
	}
	signature, err := readAll(src, signatureName, 4096)
	if err != nil {
		signature = nil
	}
	return b.unseal(data, signature)
}
