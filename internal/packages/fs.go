package packages

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// stamp tracks the file version from fsx.Settled and the read timestamp for cache invalidation.
type stamp struct {
	version string
	read    time.Time
}

// Maximum cached file entries retained per kept map.
const keptFiles = 64

// kept caches parsed file values by path and invalidates entries when the underlying file changes.
type kept[T any] struct {
	mu    sync.Mutex
	files map[string]keptFile[T]
}

type keptFile[T any] struct {
	stamp stamp
	value T
}

// of returns the cached value for path or invokes read if missing or stale. Errors are never cached.
func (k *kept[T]) of(path string, read func() (T, error)) (T, error) {
	version, settled := fsx.Settled(path)
	if version == "" {
		return read()
	}
	k.mu.Lock()
	found, ok := k.files[path]
	k.mu.Unlock()
	if ok && settled && found.stamp.version == version {
		return found.value, nil
	}
	at := time.Now()
	value, err := read()
	if err != nil || !settled {
		return value, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.files == nil {
		k.files = map[string]keptFile[T]{}
	}
	if _, ok := k.files[path]; !ok && len(k.files) >= keptFiles {
		oldest := ""
		for other, file := range k.files {
			if oldest == "" || file.stamp.read.Before(k.files[oldest].stamp.read) {
				oldest = other
			}
		}
		delete(k.files, oldest)
	}
	k.files[path] = keptFile[T]{stamp: stamp{version: version, read: at}, value: value}
	return value, nil
}

// removeTree deletes a directory tree, refusing symlinks and Windows junctions.
func removeTree(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 || junction(path) {
		return &fs.PathError{Op: "remove", Path: path, Err: errors.New("target is a link, not a directory")}
	}
	return fsx.Retry(func() error { return os.RemoveAll(path) })
}

// removeQuiet deletes a real directory tree and ignores links and errors.
func removeQuiet(path string) {
	if st, err := os.Lstat(path); err == nil && st.IsDir() && st.Mode()&fs.ModeSymlink == 0 && !junction(path) {
		_ = os.RemoveAll(path)
	}
}
