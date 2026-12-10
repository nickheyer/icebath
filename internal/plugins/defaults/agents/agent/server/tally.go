package server

import (
	"slices"
	"sync"
)

// Names of refused tools a tally keeps at most
const refusedNames = 5

// Tool calls a turn attempted, those a guard or an approval refused, and the names of the refused tools. The calls of a batch count from
// their own goroutines, so each count is under mu. A nil tally counts nothing
type tally struct {
	mu        sync.Mutex
	attempted int
	refused   int
	names     []string
}

// attempt counts one call the turn attempted, one whose arguments never parsed too
func (t *tally) attempt() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.attempted++
}

// refuse counts one call refused before its tool ran, its tool's name kept once while fewer than refusedNames are kept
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

// export returns what the turn's result carries of the tally: the attempted and refused counts and a copy of the refused names. nil when
// the turn attempted no call, so a turn that called no tool says nothing of refusals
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
