package tools

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Folders the hints most recently given were of, which the report of the install lists
const recentKept = 10

// The hints of the folders the agent's work first enters in each session: the instruction files of a folder a tool call reaches for the
// first time, and of the folders between it and the session's own, added after the call's result, never to the system prompt, which so
// stays as the provider's prompt cache holds it
type Hints struct {
	// Tools whose guards refuse reads, which a hint never reads past
	guards *tools.Registry
	// Sessions, whose model view tells what was hinted before a session was seen here or after its context was compacted
	sessions *sessions.Registry

	mu     sync.Mutex
	visits map[string]*visit
	given  Given
	// Hears of each hint as it is given or held back, nil while nothing does
	told atomic.Pointer[func(outcome string)]
}

// What came of the hints since icebath started
type Given struct {
	// Hints given, those held back as they looked like instructions slipped in by someone else, and those cut to what a hint keeps
	Hints, Blocked, Cut int
	// Instruction files the newest hints were of, newest last
	Recent []string
}

// Outcomes of a hint, as monitoring counts them
const (
	OutcomeGiven    = "given"
	OutcomeBlocked  = "blocked"
	OutcomeCut      = "cut"
	OutcomeRepeated = "repeated"
)

func Register(registry *tools.Registry, store *sessions.Registry) *Hints {
	h := &Hints{guards: registry, sessions: store, visits: map[string]*visit{}}
	registry.Register(h)
	// A session closed or deleted has its folders forgotten
	store.OnRelease(func(_ context.Context, session string) { h.forget(session) })
	return h
}

// The hints bring no tools of their own
func (*Hints) Tools() []tools.Def { return nil }

// Forgets what the session was hinted once its context is compacted, so a hint the summary folded away is given again on the next visit
func (h *Hints) Compacted(_ *config.Config, session string) {
	h.forget(session)
}

func (h *Hints) forget(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.visits, session)
}

// What came of the hints since icebath started
func (h *Hints) Given() Given {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.given
	out.Recent = slices.Clone(out.Recent)
	return out
}

// Hands each hint given or held back from now on to tell, such as monitoring's count of them; tell never blocks
func (h *Hints) Telling(tell func(outcome string)) {
	h.told.Store(&tell)
}

// Counts what came of a hint of the file and tells monitoring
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
