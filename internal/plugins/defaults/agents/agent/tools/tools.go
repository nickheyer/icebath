package tools

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Maximum number of recently injected hint paths retained for status reporting.
const recentKept = 10

// Hints injects subdirectory instruction files after tool results on first access, keeping the system prompt stable for caching.
type Hints struct {
	// Tool registry used to enforce read guards on hint files.
	guards *tools.Registry
	// Session registry used to recall previously injected hints.
	sessions *sessions.Registry

	mu     sync.Mutex
	visits map[string]*visit
	given  Given
	// Optional callback notified with each hint outcome.
	told atomic.Pointer[func(outcome string)]
}

// Given summarizes subdirectory hint activity since startup.
type Given struct {
	// Counts of hints injected, blocked for suspected injection, and truncated to the size limit.
	Hints, Blocked, Cut int
	// Most recently hinted instruction file paths, newest last.
	Recent []string
}

// Hint outcome constants reported to monitoring.
const (
	OutcomeGiven    = "given"
	OutcomeBlocked  = "blocked"
	OutcomeCut      = "cut"
	OutcomeRepeated = "repeated"
)

func Register(registry *tools.Registry, store *sessions.Registry) *Hints {
	h := &Hints{guards: registry, sessions: store, visits: map[string]*visit{}}
	registry.Register(h)
	// Clear cached visit state when a session is released.
	store.OnRelease(func(_ context.Context, session string) { h.forget(session) })
	return h
}

// Tools returns nil because Hints only appends context to existing tool calls.
func (*Hints) Tools() []tools.Def { return nil }

// Compacted clears a session's hint cache after compaction so folded hints can be re-injected.
func (h *Hints) Compacted(_ *config.Config, session string) {
	h.forget(session)
}

func (h *Hints) forget(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.visits, session)
}

// Given returns a snapshot of hint statistics since startup.
func (h *Hints) Given() Given {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.given
	out.Recent = slices.Clone(out.Recent)
	return out
}

// Telling registers a non-blocking callback for hint outcomes.
func (h *Hints) Telling(tell func(outcome string)) {
	h.told.Store(&tell)
}

// count records a hint outcome and invokes the monitoring callback if set.
func (h *Hints) count(outcome, path string) {
	h.mu.Lock()
	switch outcome {
	case OutcomeBlocked:
		h.given.Blocked++
	case OutcomeCut:
		h.given.Cut++
	}
	if outcome != OutcomeRepeated {
		h.given.Hints++
		h.given.Recent = append(h.given.Recent, path)
		if len(h.given.Recent) > recentKept {
			h.given.Recent = h.given.Recent[len(h.given.Recent)-recentKept:]
		}
	}
	h.mu.Unlock()
	if tell := h.told.Load(); tell != nil {
		(*tell)(outcome)
	}
}
