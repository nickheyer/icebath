package credentials

import (
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Longest what was made of a file is used before the file is read again though it did not change, and the most files whose making is kept
const (
	fileKeep  = time.Minute
	fileLimit = 64
)

// What was made of files on this computer, such as the sign-in another program keeps in one, by the path of each: used again while the file
// keeps its version and for a minute at most, made again once it moves or the file comes or goes, and made on each use while the file
// changed a moment ago, as a change right after it may keep its version. What this code writes to a file is seen at once, since a write
// forgets what was made of it. What is kept is what a read already holds in memory as it is used, and only for that minute
type Files[T any] struct {
	mu   sync.Mutex
	kept map[string]madeOf[T]
}

// What was made of a file, the version of the file it was made from and when
type madeOf[T any] struct {
	version string
	at      time.Time
	value   T
}

// What read makes of the file at the path: what it made before while the file is as it was then and a minute has not passed, otherwise made
// now and kept once the file is settled
func (f *Files[T]) Read(path string, read func() T) T {
	version, settled := fsx.Settled(path)
	f.mu.Lock()
	kept, ok := f.kept[path]
	f.mu.Unlock()
	if settled && ok && kept.version == version && time.Since(kept.at) < fileKeep {
		return kept.value
	}
	value := read()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !settled {
		delete(f.kept, path)
		return value
	}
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
	f.kept[path] = madeOf[T]{version: version, at: time.Now(), value: value}
	return value
}

// Forgets what was made of the file at the path, so the next read reads it, as after this code wrote or removed it
func (f *Files[T]) Forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}
