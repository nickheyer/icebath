// Package registry provides generic, deterministic, freeze-capable registries
// for static and extension-provided registrations.
package registry

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
)

// List maintains an ordered collection of items with optional freeze-after-boot
// enforcement and reverse-order LIFO closing for items implementing io.Closer.
type List[V any] struct {
	mu     sync.RWMutex
	frozen bool
	closed bool
	items  []V
}

// Register appends one or more items to the list.
// It panics if called after Freeze.
func (l *List[V]) Register(items ...V) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.frozen {
		panic("registry: register called after freeze")
	}
	l.items = append(l.items, items...)
}

// Freeze prevents any subsequent static registrations on the list.
func (l *List[V]) Freeze() {
	l.mu.Lock()
	l.frozen = true
	l.mu.Unlock()
}

// Frozen reports whether the list has been frozen.
func (l *List[V]) Frozen() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.frozen
}

// Len returns the number of registered items.
func (l *List[V]) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.items)
}

// All returns a shallow copy of the registered items in registration order.
func (l *List[V]) All() []V {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.items)
}

// Close freezes the list and closes every item implementing io.Closer in reverse registration order at most once.
func (l *List[V]) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	l.frozen = true
	items := slices.Clone(l.items)
	l.mu.Unlock()
	var errs []error
	for _, item := range slices.Backward(items) {
		if closer, ok := any(item).(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

// Keyed maintains a deterministic ordered collection indexed by key for O(1)
// lookups, with optional dynamic providers for runtime-loaded extensions.
type Keyed[K comparable, V any] struct {
	mu      sync.RWMutex
	frozen  bool
	closed  bool
	keyOf   func(V) K
	items   []V
	index   map[K]int
	dynamic []func() []V
}

// NewKeyed creates an empty keyed registry using keyOf to extract keys.
func NewKeyed[K comparable, V any](keyOf func(V) K) *Keyed[K, V] {
	return &Keyed[K, V]{
		keyOf: keyOf,
		index: make(map[K]int),
	}
}

// Register adds one or more static items, rejecting duplicates or calls after Freeze.
func (r *Keyed[K, V]) Register(items ...V) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		return errors.New("registry: register called after freeze")
	}
	if r.index == nil {
		r.index = make(map[K]int)
	}
	seen := make(map[K]struct{}, len(items))
	for _, item := range items {
		k := r.keyOf(item)
		if _, exists := r.index[k]; exists {
			return fmt.Errorf("registry: duplicate key %v", k)
		}
		if _, exists := seen[k]; exists {
			return fmt.Errorf("registry: duplicate key %v", k)
		}
		seen[k] = struct{}{}
	}
	for _, item := range items {
		k := r.keyOf(item)
		r.index[k] = len(r.items)
		r.items = append(r.items, item)
	}
	return nil
}

// MustRegister registers items and panics on error.
func (r *Keyed[K, V]) MustRegister(items ...V) {
	if err := r.Register(items...); err != nil {
		panic(err)
	}
}

// AddDynamic registers a runtime source queried after static items, with matching static keys taking precedence.
func (r *Keyed[K, V]) AddDynamic(fn func() []V) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamic = append(r.dynamic, fn)
}

// Freeze locks static registrations.
func (r *Keyed[K, V]) Freeze() {
	r.mu.Lock()
	r.frozen = true
	r.mu.Unlock()
}

// Get returns the item registered for key, checking static entries then dynamic sources.
func (r *Keyed[K, V]) Get(key K) (V, bool) {
	r.mu.RLock()
	if idx, ok := r.index[key]; ok {
		item := r.items[idx]
		r.mu.RUnlock()
		return item, true
	}
	dyn := slices.Clone(r.dynamic)
	keyOf := r.keyOf
	r.mu.RUnlock()

	for _, fn := range dyn {
		for _, item := range fn() {
			if keyOf(item) == key {
				return item, true
			}
		}
	}
	var zero V
	return zero, false
}

// Has reports whether key is present in the registry.
func (r *Keyed[K, V]) Has(key K) bool {
	_, ok := r.Get(key)
	return ok
}

// All returns static items in registration order followed by non-shadowed dynamic items.
func (r *Keyed[K, V]) All() []V {
	r.mu.RLock()
	out := slices.Clone(r.items)
	dyn := slices.Clone(r.dynamic)
	keyOf := r.keyOf
	var seen map[K]bool
	if len(dyn) > 0 {
		seen = make(map[K]bool, len(r.index))
		for k := range r.index {
			seen[k] = true
		}
	}
	r.mu.RUnlock()

	for _, fn := range dyn {
		for _, item := range fn() {
			k := keyOf(item)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, item)
		}
	}
	return out
}

// Close freezes the registry and closes every static item implementing io.Closer in reverse registration order at most once.
func (r *Keyed[K, V]) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.frozen = true
	items := slices.Clone(r.items)
	r.mu.Unlock()
	var errs []error
	for _, item := range slices.Backward(items) {
		if closer, ok := any(item).(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}
