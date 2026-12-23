package credentials

import (
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// File cache TTL and maximum entry count.
const (
	fileKeep  = time.Minute
	fileLimit = 64
)

// Files caches parsed values derived from local files, invalidated when the file settles with a new version or after fileKeep.
type Files[T any] struct {
	mu   sync.Mutex
	kept map[string]madeOf[T]
}

// madeOf stores a cached value along with the file version and timestamp.
type madeOf[T any] struct {
	version string
	at      time.Time
	value   T
}

// Read returns the cached value for path if settled and fresh, or invokes read and caches the result.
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

// Forget evicts path from the cache so the next Read reloads it.
func (f *Files[T]) Forget(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kept, path)
}
