package server

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestDelegateResultsStayWhole checks that delegate_task requests full tool previews without truncation.
func TestDelegateResultsStayWhole(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	backends := delegation.New(cfg)
	a := newTestAgent(t, cfg, nil)
	a.delegation = &backends.Registry
	defs := delegates{a}.Tools()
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
	return newTestAgent(t, cfg, &host.Registry), store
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

// Verify that checkBatch refuses a placeholder goal and a goal holding an unexpanded template marker, and passes a real goal.
func TestBatchGoalsRefusePlaceholdersAndTemplates(t *testing.T) {
	for goal, want := range map[string]string{
		"Task 3":                             `Task 0 has a placeholder goal ("Task 3").`,
		"todo":                               `Task 0 has a placeholder goal ("todo").`,
		"Summarize the <file name> contents": `Task 0 goal contains an unexpanded template marker ("<file name>").`,
		"Read {repo_path} and report":        `Task 0 goal contains an unexpanded template marker ("{repo_path}").`,
		"Check the deploy logs for errors":   "",
	} {
		got := checkBatch([]*task{{goal: goal}})
		if want == "" && got != "" || !strings.HasPrefix(got, want) {
			t.Errorf("checkBatch(%q) = %q, want it to start with %q", goal, got, want)
		}
	}
}

// Verify that chat app sessions join subagents inline when settings ask for it while sessions without a chat thread never do, and
// that a call summary keeps the file and URL targets among the arguments.
func TestSubagentSurfacesAndTargets(t *testing.T) {
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	cfg.Register(config.Sections{{Key: delegationconfig.Key, Title: "Subagents", Settings: []config.Setting{
		{Key: delegationconfig.GatewayMode, Title: "Chat apps", Default: delegationconfig.GatewayInline},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for platform, want := range map[string]bool{"telegram": true, " TUI ": false, "": false, "msgraph_webhook": false, "desktop": false} {
		if got := inlineChats(cfg, platform); got != want {
			t.Errorf("inlineChats(%q) = %v, want %v", platform, got, want)
		}
	}
	got := argumentSummary(unmasked(t, "default", "vault-secret-value"),
		`{"content": "x", "file_path": "/tmp/a.txt", "URL": "https://example.com:8080/p?q=1"}`)
	if want := []string{"URL", "content", "file_path"}; !slices.Equal(got.Keys, want) {
		t.Errorf("summary keys = %q, want %q", got.Keys, want)
	}
	if len(got.Targets) != 2 || got.Targets["file_path"] != "/tmp/a.txt" || got.Targets["url"] != "https://example.com:8080/p" {
		t.Errorf("summary targets = %v, want the file path and the URL without its query", got.Targets)
	}
}

// Verify that a stopped subagent resumes by the mode and delay its failure reason sets, at the provider's reset time when one is
// given, and only after a fix for a reason with no default.
func TestStoppedSubagentsResumeByReason(t *testing.T) {
	for _, c := range []struct {
		reason string
		mode   string
		delay  time.Duration
	}{
		{string(provider.ReasonRateLimit), resumeAt, 15 * time.Minute},
		{string(provider.ErrNetwork), resumeAt, 5 * time.Minute},
		{fault.ReasonSessionBusy, resumeAt, 30 * time.Second},
		{string(provider.ReasonContentPolicy), resumeHandoff, 0},
		{string(provider.ReasonEncrypted), resumeRepair, 0},
		{string(provider.ReasonBilling), resumeOnFix, 0},
		{"something new", resumeOnFix, 0},
	} {
		before := time.Now()
		state, mode, next := classify(&entry{Status: "failed", FailureReason: c.reason}, "")
		if state != authority.SubagentResumable || mode != c.mode {
			t.Errorf("classify(%q) = %s, %q, want %s, %q", c.reason, state, mode, authority.SubagentResumable, c.mode)
		}
		switch {
		case c.delay == 0 && !next.IsZero():
			t.Errorf("classify(%q) resumes at %v, want no time", c.reason, next)
		case c.delay > 0 && (next.Before(before.Add(c.delay)) || next.After(time.Now().Add(c.delay))):
			t.Errorf("classify(%q) resumes at %v, want %v from now", c.reason, next, c.delay)
		}
	}
	resets := 1.8e9
	for _, reason := range []string{string(provider.ErrQuota), string(provider.ReasonBilling)} {
		_, mode, next := classify(&entry{Status: "failed", FailureReason: reason, FailureResetsAt: &resets}, "")
		if want := time.UnixMilli(int64(resets * 1000)); mode != resumeAt || !next.Equal(want) {
			t.Errorf("classify(%q) with a reset time = %q at %v, want %q at %v", reason, mode, next, resumeAt, want)
		}
	}
}
