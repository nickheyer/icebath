package models

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// readsLimit caps the number of cached entries in Reads before pruning.
const readsLimit = 256

// readWait caps how long an in-flight read may run before cancellation.
const readWait = 10 * time.Minute

// Reads deduplicates concurrent slow lookups by key and caches results for their returned TTL.
type Reads[T any] struct {
	mu   sync.Mutex
	kept map[string]*readOf[T]
}

// readOf tracks a cached value, its expiration, and any in-flight read signal.
type readOf[T any] struct {
	value   T
	until   time.Time
	have    bool
	running chan struct{}
}

// Get returns a fresh cached value, joins an in-flight read, or starts a new read in a detached context.
func (r *Reads[T]) Get(ctx context.Context, key string, fresh bool, read func(ctx context.Context) (T, time.Duration)) T {
	r.mu.Lock()
	if r.kept == nil {
		r.kept = map[string]*readOf[T]{}
	}
	entry := r.kept[key]
	if entry != nil && entry.have && !fresh && time.Now().Before(entry.until) {
		value := entry.value
		r.mu.Unlock()
		return value
	}
	if entry != nil && entry.running != nil {
		running := entry.running
		r.mu.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return entry.value
	}
	if entry == nil {
		r.prune()
		entry = &readOf[T]{}
		r.kept[key] = entry
	}
	done := make(chan struct{})
	entry.running = done
	r.mu.Unlock()
	// Run the read in a detached, bounded context so caller cancellation does not abort shared work.
	go func() {
		reading, cancel := context.WithTimeout(context.WithoutCancel(ctx), readWait)
		defer cancel()
		finished := false
		defer func() {
			r.mu.Lock()
			if !finished {
				entry.running = nil
			}
			r.mu.Unlock()
			close(done)
		}()
		value, keep := read(reading)
		r.mu.Lock()
		entry.value, entry.until, entry.have, entry.running = value, time.Now().Add(keep), true, nil
		finished = true
		r.mu.Unlock()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return entry.value
}

// Keep stores a value directly in the cache for the specified duration.
func (r *Reads[T]) Keep(key string, value T, keep time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kept == nil {
		r.kept = map[string]*readOf[T]{}
	}
	entry := r.kept[key]
	if entry == nil {
		r.prune()
		entry = &readOf[T]{}
		r.kept[key] = entry
	}
	entry.value, entry.until, entry.have = value, time.Now().Add(keep), true
}

// Drop removes cached entries matching prefix, or all entries when prefix is empty.
func (r *Reads[T]) Drop(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.kept {
		if strings.HasPrefix(key, prefix) {
			delete(r.kept, key)
		}
	}
}

// prune removes expired entries and evicts the oldest entries until below readsLimit (caller must lock mu).
func (r *Reads[T]) prune() {
	now := time.Now()
	for key, entry := range r.kept {
		if entry.running == nil && !now.Before(entry.until) {
			delete(r.kept, key)
		}
	}
	for len(r.kept) >= readsLimit {
		oldest := ""
		for key, entry := range r.kept {
			if entry.running == nil && (oldest == "" || entry.until.Before(r.kept[oldest].until)) {
				oldest = key
			}
		}
		if oldest == "" {
			return
		}
		delete(r.kept, oldest)
	}
}

// fileMemo caches a parsed value derived from a file until the file version changes.
type fileMemo[T any] struct {
	mu      sync.Mutex
	version string
	made    bool
	value   T
	// making is closed when an active load completes, or nil when idle.
	making chan struct{}
}

// read returns the cached value for path if settled and unchanged, otherwise calling load.
func (f *fileMemo[T]) read(path string, load func() T) (T, time.Time, bool) {
	version, settled := fsx.Settled(path)
	info, err := os.Stat(path)
	if err != nil {
		var none T
		return none, time.Time{}, false
	}
	if !settled {
		return load(), info.ModTime(), true
	}
	for {
		f.mu.Lock()
		if f.made && f.version == version {
			value := f.value
			f.mu.Unlock()
			return value, info.ModTime(), true
		}
		if f.making != nil {
			making := f.making
			f.mu.Unlock()
			<-making
			continue
		}
		done := make(chan struct{})
		f.making = done
		f.mu.Unlock()
		value := load()
		f.mu.Lock()
		f.version, f.value, f.made, f.making = version, value, true, nil
		f.mu.Unlock()
		close(done)
		return value, info.ModTime(), true
	}
}

// forget invalidates the cached value so the next read reloads from disk.
func (f *fileMemo[T]) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.made = false
}
