package server

import (
	"slices"
	"sync"
)

// Maximum number of refused tool names retained in a tally.
const refusedNames = 5

// tally tracks attempted and refused tool calls across concurrent batch goroutines under mu (a nil tally is a no-op).
type tally struct {
	mu        sync.Mutex
	attempted int
	refused   int
	names     []string
}

// attempt increments the attempted tool call count.
func (t *tally) attempt() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.attempted++
}

// refuse increments the refused count and records up to refusedNames unique tool names.
func (t *tally) refuse(name string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refused++
	if len(t.names) < refusedNames && !slices.Contains(t.names, name) {
		t.names = append(t.names, name)
	}
}

// export returns the attempted count, refused count, and refused tool names, or nil if no tool calls were attempted.
func (t *tally) export() map[string]any {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attempted == 0 {
		return nil
	}
	return map[string]any{"tool_calls_attempted": t.attempted, "tool_calls_refused": t.refused,
		"tool_calls_refused_names": append([]string{}, t.names...)}
}

// counts returns the attempted and refused tool call counts and the refused tool names, oldest first.
func (t *tally) counts() (attempted, refused int, names []string) {
	if t == nil {
		return 0, 0, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attempted, t.refused, slices.Clone(t.names)
}

// turnTally is what the end of a turn tells the runner about its tool calls and a session store fault.
type turnTally struct {
	attempted, refused int
	names              []string
	// Session store fault cause when the turn failed persisting the session, or empty.
	stored string
}
