package models

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Most keys whose reads a Reads keeps
const readsLimit = 256

// Longest one read may take, however large what it fetches, before its context ends
const readWait = 10 * time.Minute

// What slow reads gave, such as a provider's listing asked over the network, kept by key for as long as each read says: one read of a key
// at a time, the callers that ask while it runs waiting for its answer rather than asking again
type Reads[T any] struct {
	mu   sync.Mutex
	kept map[string]*readOf[T]
}

// What the last read of a key gave and until when it stands, and the read under way, whose channel closes as it ends
type readOf[T any] struct {
	value   T
	until   time.Time
	have    bool
	running chan struct{}
}

// Value of the key: what a read gave while it stands, otherwise what the read under way gives, otherwise what read gives now, kept as long
// as read says. Fresh reads now whatever stands, though a read under way is still waited for rather than made twice. A read runs in a
// context of its own that the caller ending does not end, so whoever waits for it gets its answer. A caller that ends while it waits, the
// one that started the read too, takes what stood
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
	// The read runs on its own, so the caller that started it ends at its context as every caller that waits for it does. It is bounded,
	// and a read that ends without a value still ends, so a source that never answers leaves the key to be read again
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

// Keeps a value read some other way for the key, standing as long as keep says, such as a listing read for the list of models that answers
// for its details too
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

// Drops what was read for every key that starts with the prefix, every key for an empty prefix, a read under way included: whoever waits
// for that read still gets its answer, and the next Get of the key reads again
func (r *Reads[T]) Drop(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.kept {
		if strings.HasPrefix(key, prefix) {
			delete(r.kept, key)
		}
	}
}

// Drops the reads past their time and none running, then the oldest while too many are kept. Called with mu held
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

// What was made of one file of the profile's caches, used again while the file keeps its version: made once for a settled version of the
// file however many ask for it at once, what is made never changed by those who read it
type fileMemo[T any] struct {
	mu      sync.Mutex
	version string
	made    bool
	value   T
	// Closed as the making under way ends, nil while none runs
	making chan struct{}
}

// What load makes of the file at the path as it is now, with when the file was last written. false when the file is not there or can't be
// told, which load is not asked about. A file changed a moment ago is made again on each read and not kept, as a change right after it
// may keep its version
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

// Forgets what was made of the file, as after this code wrote it
func (f *fileMemo[T]) forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.made = false
}
