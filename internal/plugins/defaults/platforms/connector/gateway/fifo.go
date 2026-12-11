package gateway

import "container/list"

// fifo is a map bounded to a capacity that forgets its oldest entries first. Every operation is constant time, since inbound
// delivery refreshes entries on every message.
type fifo[K comparable, V any] struct {
	limit int
	// order holds keys oldest first; values maps each key to its value and its place in order.
	order  *list.List
	values map[K]slot[K, V]
}

// slot is one fifo entry.
type slot[K comparable, V any] struct {
	value V
	place *list.Element
}

// newFifo returns an empty fifo holding at most limit entries.
func newFifo[K comparable, V any](limit int) *fifo[K, V] {
	return &fifo[K, V]{limit: limit, order: list.New(), values: map[K]slot[K, V]{}}
}

// put stores value under key, refreshing its age, and evicts the oldest entries over the limit.
func (f *fifo[K, V]) put(key K, value V) {
	if entry, ok := f.values[key]; ok {
		f.order.MoveToBack(entry.place)
		f.values[key] = slot[K, V]{value: value, place: entry.place}
		return
	}
	f.values[key] = slot[K, V]{value: value, place: f.order.PushBack(key)}
	for len(f.values) > f.limit {
		oldest := f.order.Front()
		f.order.Remove(oldest)
		delete(f.values, oldest.Value.(K))
	}
}

// get returns the value under key.
func (f *fifo[K, V]) get(key K) (V, bool) {
	entry, ok := f.values[key]
	return entry.value, ok
}

// has reports whether key is present.
func (f *fifo[K, V]) has(key K) bool {
	_, ok := f.values[key]
	return ok
}

// drop removes key.
func (f *fifo[K, V]) drop(key K) {
	if entry, ok := f.values[key]; ok {
		f.order.Remove(entry.place)
		delete(f.values, key)
	}
}

// keys returns the keys oldest first.
func (f *fifo[K, V]) keys() []K {
	out := make([]K, 0, len(f.values))
	for place := f.order.Front(); place != nil; place = place.Next() {
		out = append(out, place.Value.(K))
	}
	return out
}
