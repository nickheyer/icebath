package speech

import (
	"context"
	"slices"
	"sync"
)

// Maximum number of local voice models kept loaded concurrently.
const residentMax = 3

// Model represents a loaded local voice model that releases resources on Close.
type Model interface {
	Close()
}

type residentEntry[T Model] struct {
	model   T
	refs    int
	closing bool
}

// Resident caches up to residentMax loaded voice models by key with singleflight loading, reference counting, and LRU eviction.
type Resident[T Model] struct {
	mu   sync.Mutex
	keys []string
	held map[string]*residentEntry[T]
	// loads are the loads in flight, guarded by mu.
	loads Flights[T, *residentEntry[T]]
	// generation counts the Clear calls, so a load that began before one does not cache what it loaded.
	generation int
}

// Acquire returns the cached or newly loaded model for key along with a release callback that keeps the model open while in use. A load
// runs under a context of its own, so one caller's context ending never fails the load for the others waiting on it: that caller
// returns at once, and the load is canceled only when no caller is left waiting for it. A load that still ends well is cached for the
// next caller.
func (r *Resident[T]) Acquire(ctx context.Context, key string, load func(context.Context) (T, error)) (T, bool, func(), error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return zero, false, func() {}, err
		}
		r.mu.Lock()
		if e, ok := r.held[key]; ok {
			if live, ok := any(e.model).(interface{ Alive() bool }); ok && !live.Alive() {
				delete(r.held, key)
				r.keys = slices.DeleteFunc(r.keys, func(k string) bool { return k == key })
				e.closing = true
				shouldClose := e.refs == 0
				r.mu.Unlock()
				if shouldClose {
					go e.model.Close()
				}
				continue
			}
			e.refs++
			r.keys = append(slices.DeleteFunc(r.keys, func(k string) bool { return k == key }), key)
			r.mu.Unlock()
			var once sync.Once
			return e.model, true, func() { once.Do(func() { r.release(e) }) }, nil
		}
		gen := r.generation
		entry, joined, err := r.loads.Load(ctx, &r.mu, key, load, Landing[T, *residentEntry[T]]{
			Land: func(model T, leased bool) (*residentEntry[T], func()) { return r.land(key, gen, model, leased) },
			Drop: r.release,
		})
		if err != nil {
			return zero, false, func() {}, err
		}
		if joined {
			continue
		}
		var once sync.Once
		return entry.model, false, func() { once.Do(func() { r.release(entry) }) }, nil
	}
}

// land keeps a model whose load began at generation gen, with r.mu held, and returns its entry and the closing left to do once r.mu is
// released. The entry holds one reference for the caller that began the load when leased is set. The model is cached, in place of an
// earlier one under key and of the least recently used one past residentMax, unless Clear ran during the load: then it stays uncached
// and closes once that caller releases it, or at once when that caller left.
func (r *Resident[T]) land(key string, gen int, model T, leased bool) (*residentEntry[T], func()) {
	e := &residentEntry[T]{model: model}
	if leased {
		e.refs = 1
	}
	var toClose []T
	if r.generation != gen {
		e.closing = true
		if !leased {
			toClose = append(toClose, model)
		}
	} else {
		if r.held == nil {
			r.held = map[string]*residentEntry[T]{}
		}
		if prev, ok := r.held[key]; ok {
			r.keys = slices.DeleteFunc(r.keys, func(k string) bool { return k == key })
			prev.closing = true
			if prev.refs == 0 {
				toClose = append(toClose, prev.model)
			}
		}
		r.held[key] = e
		r.keys = append(r.keys, key)
		for len(r.keys) > residentMax {
			oldestKey := r.keys[0]
			r.keys = r.keys[1:]
			if old := r.held[oldestKey]; old != nil {
				delete(r.held, oldestKey)
				old.closing = true
				if old.refs == 0 {
					toClose = append(toClose, old.model)
				}
			}
		}
	}
	return e, func() {
		for _, old := range toClose {
			go old.Close()
		}
	}
}

func (r *Resident[T]) release(e *residentEntry[T]) {
	r.mu.Lock()
	e.refs--
	shouldClose := e.closing && e.refs == 0
	r.mu.Unlock()
	if shouldClose {
		go e.model.Close()
	}
}

// Evict removes target from the cache if it is still stored under key, closing it once all active callers release it.
func (r *Resident[T]) Evict(key string, target T) {
	r.mu.Lock()
	e, ok := r.held[key]
	if !ok || any(e.model) != any(target) {
		r.mu.Unlock()
		return
	}
	delete(r.held, key)
	r.keys = slices.DeleteFunc(r.keys, func(k string) bool { return k == key })
	e.closing = true
	shouldClose := e.refs == 0
	r.mu.Unlock()
	if shouldClose {
		go e.model.Close()
	}
}

// Clear evicts all cached models, closing idle entries immediately and in-flight entries once released. A model still loading is
// handed to the caller that began its load without being cached.
func (r *Resident[T]) Clear() int {
	r.mu.Lock()
	r.generation++
	held := r.held
	r.keys, r.held = nil, nil
	var toClose []T
	for _, e := range held {
		e.closing = true
		if e.refs == 0 {
			toClose = append(toClose, e.model)
		}
	}
	r.mu.Unlock()
	for _, model := range toClose {
		go model.Close()
	}
	return len(held)
}
