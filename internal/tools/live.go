package tools

import (
	"maps"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Listeners of the notes a registry announces, by the order they were added. The zero value has none
type listeners struct {
	mu    sync.Mutex
	added int
	heard map[int]func(profile, key, text string)
}

// Announce tells every listener, in the order they were added, a note for the open sessions of the profile that something outside their
// turns went live, such as an extension installed or MCP servers reconnected. The key names what the note is of: a newer note of a key
// takes the place of an older one still queued, and an empty note withdraws it. The note reaches the listeners with every secret value
// held for the profile masked. Each listener only queues the note, so nothing blocks the caller and nothing runs past the call.
func (r *Registry) Announce(profile, key, text string) {
	text = redact.Filled(profile, text)
	l := &r.root().live
	l.mu.Lock()
	heard := make([]func(profile, key, text string), 0, len(l.heard))
	for _, id := range slices.Sorted(maps.Keys(l.heard)) {
		heard = append(heard, l.heard[id])
	}
	l.mu.Unlock()
	for _, fn := range heard {
		fn(profile, key, text)
	}
}

// Hear adds a listener of the notes Announce tells, on the registry every registrant of the host is in, until stop is called. A listener
// must return at once, as Announce calls it on its caller's path.
func (r *Registry) Hear(fn func(profile, key, text string)) (stop func()) {
	if fn == nil {
		return func() {}
	}
	l := &r.root().live
	l.mu.Lock()
	defer l.mu.Unlock()
	l.added++
	id := l.added
	if l.heard == nil {
		l.heard = map[int]func(profile, key, text string){}
	}
	l.heard[id] = fn
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.heard, id)
	}
}
