package server

import (
	"context"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestDelegateResultsStayWhole checks that delegate_task requests full tool previews without truncation.
func TestDelegateResultsStayWhole(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	backends := delegation.New(cfg)
	defs := delegates{&Agent{ctx: t.Context(), config: cfg, delegation: &backends.Registry}}.Tools()
	if len(defs) != 1 || defs[0].Name != "delegate_task" {
		t.Fatalf("got %d delegation tools, want 1 (delegate_task)", len(defs))
	}
	if got := defs[0].Preview; !got.Whole || got.Long || len(got.Bodies) > 0 || len(got.Scalars) > 0 {
		t.Errorf("delegate_task preview = %+v, want Whole=true with no truncation", got)
	}
}

// costQueued records a queued usage delta and its target session ID.
type costQueued struct {
	session string
	delta   sessions.UsageDelta
}

// costStore is a mock sessions.Store that records QueueUsage deltas and respects context cancellation.
type costStore struct {
	sessions.Store
	mu      sync.Mutex
	records map[string]*sessionsv1.Session
	queued  []costQueued
}

func (s *costStore) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": s} }

func (s *costStore) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.records[id]; ok {
		return record, nil
	}
	return nil, sessions.ErrNotFound
}

func (s *costStore) QueueUsage(ctx context.Context, id string, delta sessions.UsageDelta) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, costQueued{session: id, delta: delta})
	return nil
}

// taken returns and clears all queued usage deltas.
func (s *costStore) taken() []costQueued {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := s.queued
	s.queued = nil
	return queued
}

// costAgent creates an Agent backed by a costStore containing records.
func costAgent(t *testing.T, records map[string]*sessionsv1.Session) (*Agent, *costStore) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &costStore{records: records}
	host.Register(store)
	return &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}, store
}

// TestSubagentCostIsQueued verifies that subagent costs are rolled up into the parent session's usage queue, updating CostStatus and
// CostSource only when unset or unknown.
func TestSubagentCostIsQueued(t *testing.T) {
	record := func(status, source string) *sessionsv1.Session {
		return &sessionsv1.Session{Source: "cli", Profile: "work", Usage: &sessionsv1.Usage{CostStatus: status, CostSource: source}}
	}
	a, store := costAgent(t, map[string]*sessionsv1.Session{"unknown": record("unknown", "none"), "blank": record("", ""),
		"stated": record("actual", "provider"), "included": record("included", "none"), "unsourced": record("unknown", "provider")})
	a.runs = map[string]*run{"running": {profile: "home", known: &sessionsv1.Session{Source: "telegram"}}}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	for _, c := range []struct {
		name, session string
		ctx           context.Context
		total         float64
		want          sessions.UsageDelta
	}{
		{"session with unknown cost status and no source", "unknown", t.Context(), 0.25, sessions.UsageDelta{Estimated: 0.25,
			CostStatus: "estimated", CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"session with blank cost status and source", "blank", t.Context(), 0.5, sessions.UsageDelta{Estimated: 0.5, CostStatus: "estimated",
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"session with existing cost status and source", "stated", t.Context(), 1.5, sessions.UsageDelta{Estimated: 1.5, Source: "cli",
			Profile: "work", Task: subagentTask}},
		{"session with known cost status and no source", "included", t.Context(), 0.75, sessions.UsageDelta{Estimated: 0.75,
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"session with unknown cost status and existing source", "unsourced", t.Context(), 2, sessions.UsageDelta{Estimated: 2,
			CostStatus: "estimated", Source: "cli", Profile: "work", Task: subagentTask}},
		{"parent with cancelled context", "unknown", stopped, 0.125, sessions.UsageDelta{Estimated: 0.125, CostStatus: "estimated",
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"session missing from store but active in agent", "running", t.Context(), 3, sessions.UsageDelta{Estimated: 3,
			Source: "telegram", Profile: "home", Task: subagentTask}},
		{"session missing from store and agent", "gone", t.Context(), 4, sessions.UsageDelta{Estimated: 4,
			Task: subagentTask}},
	} {
		if err := a.countSubagents(c.ctx, c.session, c.total); err != nil {
			t.Errorf("%s: countSubagents failed: %v", c.name, err)
			continue
		}
		queued := store.taken()
		if len(queued) != 1 {
			t.Errorf("%s: queued %d deltas, want 1", c.name, len(queued))
			continue
		}
		if got := queued[0]; got.session != c.session || got.delta != c.want {
			t.Errorf("%s: queued %+v for %s, want %+v for %s", c.name, got.delta, got.session, c.want, c.session)
		}
	}
}
