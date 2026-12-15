// Package registry provides an ordered, concurrency-safe list of registrants that closes them in reverse order.
package registry

import (
	"errors"
	"io"
	"slices"
	"sync"
)

// List maintains an ordered collection of items and closes any io.Closer items in reverse registration order.
type List[V any] struct {
	mu    sync.RWMutex
	items []V
}

// Register appends one or more items to the list.
func (l *List[V]) Register(items ...V) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.items = append(l.items, items...)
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

// Close closes every item implementing io.Closer in reverse registration order.
// Items may reopen and be closed again on later runs, so every call closes all of them without emptying the list.
func (l *List[V]) Close() error {
	l.mu.RLock()
	items := slices.Clone(l.items)
	l.mu.RUnlock()
	var errs []error
	for _, item := range slices.Backward(items) {
		if closer, ok := any(item).(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}
