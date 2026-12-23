package tools

import (
	"maps"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// listeners stores live-announcement callbacks in registration order.
type listeners struct {
	mu    sync.Mutex
	added int
	heard map[int]func(profile, key, text string)
}

// Announce broadcasts a live event notice (such as an installed extension or reconnected MCP server) to all registered listeners
// in registration order, redacting profile secrets from text. Listeners queue updates by key (newer replaces older; empty withdraws)
// and must not block.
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

// Hear registers fn on the root registry to receive Announce notifications until stop is called.
// Listeners run synchronously on the Announce caller's goroutine and must return promptly.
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
