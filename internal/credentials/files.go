package credentials

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"
)

// Longest what was made of a file is used before the file is read again though it did not change, and the most files whose making is kept
const (
	fileKeep  = time.Minute
	fileLimit = 64
)

// What was made of files on this computer, such as the sign-in another program keeps in one, by the path of each: used again while the file
// keeps its size, modification time and mode and for a minute at most, made again once any of them moves or the file comes or goes. What
// this code writes to a file is seen at once, since a write forgets what was made of it. What is kept is what a read already holds in memory
// as it is used, and only for that minute
type Files[T any] struct {
	mu   sync.Mutex
	kept map[string]madeOf[T]
}

// What was made of a file, the stamp of the file it was made from and when
type madeOf[T any] struct {
	stamp fileStamp
	at    time.Time
	value T
}

// Size, modification time and mode of a file, or that it is not there
type fileStamp struct {
	size int64
	mod  int64
	mode fs.FileMode
	gone bool
}

// Stamp of the file at the path, false when it can't be told, such as for a folder that can't be read
func stampOf(path string) (fileStamp, bool) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fileStamp{gone: true}, true
	case err != nil:
		return fileStamp{}, false
	}
	return fileStamp{size: info.Size(), mod: info.ModTime().UnixNano(), mode: info.Mode()}, true
}

// What read makes of the file at the path: what it made before while the file is as it was then and a minute has not passed, else made now
// and kept
func (f *Files[T]) Read(path string, read func() T) T {
	stamp, known := stampOf(path)
	if !known {
		return read()
	}
	f.mu.Lock()
	kept, ok := f.kept[path]
	f.mu.Unlock()
	if ok && kept.stamp == stamp && time.Since(kept.at) < fileKeep {
		return kept.value
	}
	value := read()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kept == nil {
		f.kept = map[string]madeOf[T]{}
	}
	if _, held := f.kept[path]; !held && len(f.kept) >= fileLimit {
		oldest := ""
		for other, made := range f.kept {
			if oldest == "" || made.at.Before(f.kept[oldest].at) {
				oldest = other
			}
		}
		delete(f.kept, oldest)
	}
	f.kept[path] = madeOf[T]{stamp: stamp, at: time.Now(), value: value}
	return value
}

// Forgets what was made of the file at the path, so the next read reads it, as after this code wrote or removed it
func (f *Files[T]) Forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}
