package vad

// Ring keeps the newest items of a stream up to a limit, dropping the oldest.
type Ring[T any] struct {
	items []T
	limit int
}

// NewRing returns a ring that keeps the newest limit items, at least one.
func NewRing[T any](limit int) *Ring[T] {
	return &Ring[T]{limit: max(1, limit)}
}

// Add appends v, dropping the oldest item when the ring is full.
func (r *Ring[T]) Add(v T) {
	r.items = append(r.items, v)
	if len(r.items) > r.limit {
		r.items = append(r.items[:0:0], r.items[len(r.items)-r.limit:]...)
	}
}

// Items returns a copy of the items, oldest first.
func (r *Ring[T]) Items() []T {
	return append([]T(nil), r.items...)
}

// Len returns the number of items kept.
func (r *Ring[T]) Len() int { return len(r.items) }

// Reset drops every item.
func (r *Ring[T]) Reset() { r.items = nil }
