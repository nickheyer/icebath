package speech

import (
	"errors"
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

type inflightLoad[T Model] struct {
	done    chan struct{}
	model   T
	err     error
	waiters int
}

// Resident caches up to residentMax loaded voice models by key with singleflight loading, reference counting, and LRU eviction.
type Resident[T Model] struct {
	mu         sync.Mutex
	keys       []string
	held       map[string]*residentEntry[T]
	loading    map[string]*inflightLoad[T]
	generation int
}

// Load returns the cached model for key, or loads and caches it while evicting the least recently used entry if over residentMax.
func (r *Resident[T]) Load(key string, load func() (T, error)) (T, error) {
	model, _, err := r.Get(key, load)
	return model, err
}

// Get works like Load and also reports whether the model was already cached.
func (r *Resident[T]) Get(key string, load func() (T, error)) (T, bool, error) {
	model, cached, release, err := r.Acquire(key, load)
	if release != nil {
		release()
	}
	return model, cached, err
}

// Acquire returns the cached or newly loaded model for key along with a release callback that keeps the model open while in use.
func (r *Resident[T]) Acquire(key string, load func() (T, error)) (T, bool, func(), error) {
	var zero T
	for {
		r.mu.Lock()
		if e, ok := r.held[key]; ok {
			e.refs++
			r.keys = append(slices.DeleteFunc(r.keys, func(k string) bool { return k == key }), key)
			r.mu.Unlock()
			var once sync.Once
			return e.model, true, func() { once.Do(func() { r.release(e) }) }, nil
		}
		if wait, ok := r.loading[key]; ok {
			wait.waiters++
			r.mu.Unlock()
			<-wait.done
			r.mu.Lock()
			wait.waiters--
			r.mu.Unlock()
			if wait.err != nil {
				return zero, false, func() {}, wait.err
			}
			continue
		}
		if r.loading == nil {
			r.loading = map[string]*inflightLoad[T]{}
		}
		gen := r.generation
		flight := &inflightLoad[T]{done: make(chan struct{})}
		r.loading[key] = flight
		r.mu.Unlock()

		model, err := r.callLoad(key, flight, load)

		r.mu.Lock()
		if r.loading[key] == flight {
			delete(r.loading, key)
		}
		flight.model, flight.err = model, err
		if err != nil {
			close(flight.done)
			r.mu.Unlock()
			return zero, false, func() {}, err
		}
		if r.generation != gen {
			// Clear ran while load was in flight, so leave it uncached and close once this caller releases.
			close(flight.done)
			r.mu.Unlock()
			e := &residentEntry[T]{model: model, refs: 1, closing: true}
			var once sync.Once
			return e.model, false, func() { once.Do(func() { r.release(e) }) }, nil
		}
		if r.held == nil {
			r.held = map[string]*residentEntry[T]{}
		}
		e := &residentEntry[T]{model: model, refs: 1}
		var toClose []T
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
		close(flight.done)
		r.mu.Unlock()
		for _, old := range toClose {
			go old.Close()
		}
		var once sync.Once
		return e.model, false, func() { once.Do(func() { r.release(e) }) }, nil
	}
}

func (r *Resident[T]) callLoad(key string, flight *inflightLoad[T], load func() (T, error)) (model T, err error) {
	settled := false
	defer func() {
		if settled {
			return
		}
		r.mu.Lock()
		if r.loading[key] == flight {
			delete(r.loading, key)
		}
		flight.err = errors.New("resident model loader panicked")
		close(flight.done)
		r.mu.Unlock()
	}()
	model, err = load()
	settled = true
	return model, err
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

// Clear evicts all cached models, closing idle entries immediately and in-flight entries once released.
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
