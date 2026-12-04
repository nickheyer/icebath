package packages

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What tells whether a file was written since it was read: its version just before it was read (fsx.Settled), kept only from a settled
// file, as one changed a moment ago may change again without its version moving, and when it was read
type stamp struct {
	version string
	read    time.Time
}

// Most files whose readings one memo keeps
const keptFiles = 64

// What was made of files by their paths, each kept with the stamp of its file and made again once the file changed. Every caller shares a
// value kept, so a caller that changes what it got changes a copy of it
type kept[T any] struct {
	mu    sync.Mutex
	files map[string]keptFile[T]
}

type keptFile[T any] struct {
	stamp stamp
	value T
}

// What read makes of the file at the path, made again only once the file changed since. Read runs each time for a file that is not there,
// saying what that is, and a failure of read is never kept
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

// Removes a tree, refusing a link in its place
func removeTree(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeSymlink != 0 || junction(path) {
		return &fs.PathError{Op: "remove", Path: path, Err: errors.New("it is a link, not a folder")}
	}
	return fsx.Retry(func() error { return os.RemoveAll(path) })
}

// Removes a tree, leaving a link in its place alone and every failure unsaid
func removeQuiet(path string) {
	if st, err := os.Lstat(path); err == nil && st.IsDir() && st.Mode()&fs.ModeSymlink == 0 && !junction(path) {
		_ = os.RemoveAll(path)
	}
}
