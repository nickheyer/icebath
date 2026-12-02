package packages

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long after a change of a file its size and time of change may still not tell it from a change right after it, as a file system may
// keep the time of change to the second or two
const settling = 2 * time.Second

// What tells whether a file was written since it was read: the file as it stood just before it was read, and when it was read
type stamp struct {
	file os.FileInfo
	read time.Time
}

// Whether the file is the one read and unchanged since: the same file of the same size and time of change, read long enough after that
// change that no later one could keep its time. A file read within that time, or before its time of change as a clock set back has it, is
// read again
func (s stamp) same(info os.FileInfo) bool {
	return s.file != nil && os.SameFile(s.file, info) && info.Size() == s.file.Size() && info.ModTime().Equal(s.file.ModTime()) &&
		s.read.Sub(s.file.ModTime()) >= settling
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

// What read makes of the file at the path, made again only once the file changed since; read runs each time for a file that is not there,
// saying what that is, and a failure of read is never kept
func (k *kept[T]) of(path string, read func() (T, error)) (T, error) {
	info, err := os.Stat(path)
	if err != nil {
		return read()
	}
	k.mu.Lock()
	found, ok := k.files[path]
	k.mu.Unlock()
	if ok && found.stamp.same(info) {
		return found.value, nil
	}
	at := time.Now()
	value, err := read()
	if err != nil {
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
	k.files[path] = keptFile[T]{stamp: stamp{file: info, read: at}, value: value}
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
