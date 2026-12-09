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

// TestDelegateResultsStayWhole checks that a read of a transcript that asks for previews keeps the results of delegate_task whole, as
// upstream keeps them among its card tools: they draw a card of every subagent's outcome, which reads the whole of them
func TestDelegateResultsStayWhole(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	backends := delegation.New(cfg)
	defs := delegates{&Agent{ctx: t.Context(), config: cfg, delegation: &backends.Registry}}.Tools()
	if len(defs) != 1 || defs[0].Name != "delegate_task" {
		t.Fatalf("the delegation tools are %d, want delegate_task alone", len(defs))
	}
	if got := defs[0].Preview; !got.Whole || got.Long || len(got.Bodies) > 0 || len(got.Scalars) > 0 {
		t.Errorf("delegate_task declares the preview %+v, want it whole and nothing more", got)
	}
}

// costQueued is one usage delta a store was handed, with the session it was queued for
type costQueued struct {
	session string
	delta   sessions.UsageDelta
}

// costStore is a store with session records that keeps every usage delta queued to it, in order. Its reads and its queue refuse a context
// that ended, as the store's do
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

// taken returns the deltas queued so far and forgets them
func (s *costStore) taken() []costQueued {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := s.queued
	s.queued = nil
	return queued
}

// costAgent returns an agent over a store that holds the records, the store the agent's settings select
func costAgent(t *testing.T, records map[string]*sessionsv1.Session) (*Agent, *costStore) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &costStore{records: records}
	host.Register(store)
	return &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}, store
}

// TestSubagentCostIsQueued checks the roll-up of what subagents cost into the session that delegated to them, as upstream folds the cost of
// children into their parent: one delta through the store's usage queue that adds the cost to the estimate under the subagent task, with no
// calls, tokens, billed cost or route. The cost status becomes estimated only while the session states none or an unknown one, and the cost
// source subagent only while it states none, so a cost the session's own calls stated stays. The source and profile come from the record,
// or from the run of the session when the record can't be read, and a parent whose context ended still pays with what its record states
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
		{"a session that states an unknown cost from no source", "unknown", t.Context(), 0.25, sessions.UsageDelta{Estimated: 0.25,
			CostStatus: "estimated", CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"a session that states no cost", "blank", t.Context(), 0.5, sessions.UsageDelta{Estimated: 0.5, CostStatus: "estimated",
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"a session whose own calls stated their cost", "stated", t.Context(), 1.5, sessions.UsageDelta{Estimated: 1.5, Source: "cli",
			Profile: "work", Task: subagentTask}},
		{"a session with a known cost status and no source", "included", t.Context(), 0.75, sessions.UsageDelta{Estimated: 0.75,
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"a session with an unknown cost status from a source", "unsourced", t.Context(), 2, sessions.UsageDelta{Estimated: 2,
			CostStatus: "estimated", Source: "cli", Profile: "work", Task: subagentTask}},
		{"a parent whose context ended", "unknown", stopped, 0.125, sessions.UsageDelta{Estimated: 0.125, CostStatus: "estimated",
			CostSource: "subagent", Source: "cli", Profile: "work", Task: subagentTask}},
		{"a session whose record can't be read and which runs here", "running", t.Context(), 3, sessions.UsageDelta{Estimated: 3,
			Source: "telegram", Profile: "home", Task: subagentTask}},
		{"a session whose record can't be read and which runs nowhere here", "gone", t.Context(), 4, sessions.UsageDelta{Estimated: 4,
			Task: subagentTask}},
	} {
		if err := a.countSubagents(c.ctx, c.session, c.total); err != nil {
			t.Errorf("%s: the cost was not queued: %v", c.name, err)
			continue
		}
		queued := store.taken()
		if len(queued) != 1 {
			t.Errorf("%s: %d deltas were queued, want 1", c.name, len(queued))
			continue
		}
		if got := queued[0]; got.session != c.session || got.delta != c.want {
			t.Errorf("%s: queued %+v for %s, want %+v for %s", c.name, got.delta, got.session, c.want, c.session)
		}
	}
}
