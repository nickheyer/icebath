package speech

import (
	"slices"
	"sync"
)

// Maximum number of local voice models kept loaded concurrently.
const residentMax = 3

// Model represents a loaded local voice model that releases resources on Close.
type Model interface {
	Close()
}

// Resident caches up to residentMax loaded voice models by key with LRU eviction.
type Resident[T Model] struct {
	mu   sync.Mutex
	keys []string
	held map[string]T
}

// Load returns the cached model for key, or loads and caches it while evicting the least recently used entry if over residentMax.
func (r *Resident[T]) Load(key string, load func() (T, error)) (T, error) {
	model, _, err := r.Get(key, load)
	return model, err
}

// Get works like Load and also reports whether the model was already cached.
func (r *Resident[T]) Get(key string, load func() (T, error)) (T, bool, error) {
	r.mu.Lock()
	if model, ok := r.held[key]; ok {
		r.keys = append(slices.DeleteFunc(r.keys, func(k string) bool { return k == key }), key)
		r.mu.Unlock()
		return model, true, nil
	}
	r.mu.Unlock()
	model, err := load()
	if err != nil {
		return model, false, err
	}
	r.mu.Lock()
	if r.held == nil {
		r.held = map[string]T{}
	}
	if _, ok := r.held[key]; ok {
		r.keys = slices.DeleteFunc(r.keys, func(k string) bool { return k == key })
	}
	r.held[key] = model
	r.keys = append(r.keys, key)
	var evicted []T
	for len(r.keys) > residentMax {
		evicted = append(evicted, r.held[r.keys[0]])
		delete(r.held, r.keys[0])
		r.keys = r.keys[1:]
	}
	r.mu.Unlock()
	for _, old := range evicted {
		go old.Close()
	}
	return model, false, nil
}

// Clear closes all cached models and returns the number of evicted models.
func (r *Resident[T]) Clear() int {
	r.mu.Lock()
	held := r.held
	r.keys, r.held = nil, nil
	r.mu.Unlock()
	for _, model := range held {
		go model.Close()
	}
	return len(held)
}
