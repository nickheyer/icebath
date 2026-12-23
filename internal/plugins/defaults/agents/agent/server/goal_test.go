package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// goalChain is a mock compression-chain store for testing goal reads across continuation publishes.
type goalChain struct {
	sessions.Store
	mu      sync.Mutex
	tips    map[string]string
	goals   map[string]json.RawMessage
	reads   []string
	publish func(g *goalChain)
}

func (g *goalChain) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": g} }

func (g *goalChain) Tip(_ context.Context, id string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if tip, ok := g.tips[id]; ok {
		return tip, nil
	}
	return id, nil
}

// held returns the session's goal record after running any pending publish hook.
func (g *goalChain) held(id string) json.RawMessage {
	g.mu.Lock()
	defer g.mu.Unlock()
	if publish := g.publish; publish != nil {
		g.publish = nil
		publish(g)
	}
	g.reads = append(g.reads, id)
	return g.goals[id]
}

func (g *goalChain) ConfigValue(_ context.Context, id, key string) (json.RawMessage, error) {
	if key != goalKey {
		return nil, nil
	}
	return g.held(id), nil
}

func (g *goalChain) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	settings := map[string]json.RawMessage{}
	if raw := g.held(id); raw != nil {
		settings[goalKey] = raw
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	return &sessionsv1.Session{Id: id, Profile: "default", ModelConfig: string(data)}, nil
}

// moveGoal returns a publish hook that moves the tip and goal state from one session ID to another.
func moveGoal(from, to string) func(g *goalChain) {
	return func(g *goalChain) {
		for id, tip := range g.tips {
			if tip == from {
				g.tips[id] = to
			}
		}
		g.tips[from] = to
		g.goals[to] = g.goals[from]
		delete(g.goals, from)
	}
}

// goalAgent returns an Agent in the default profile backed by store.
func goalAgent(t *testing.T, store sessions.Registrant) *Agent {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return newTestAgent(t, cfg, &host.Registry)
}

// Verify that goal reads follow compression-chain tips across concurrent continuation publishes.
func TestGoalIsReadAtTheTipAPublishMovedItTo(t *testing.T) {
	ctx := t.Context()
	record, err := json.Marshal(goalState{Goal: "ship it", Status: agentconfig.GoalActive, MaxTurns: 5, Created: time.Unix(1000, 0).UTC(),
		Updated: time.Unix(2000, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	chain := &goalChain{tips: map[string]string{"s1": "s2"}, goals: map[string]json.RawMessage{"s2": record}}
	a := goalAgent(t, chain)
	g, err := a.recordedGoalOf(ctx, "s1")
	if err != nil || g == nil || g.Goal != "ship it" || !slices.Equal(chain.reads, []string{"s2"}) {
		t.Fatalf("recordedGoalOf = (%+v, %v), reads = %v; want goal read once at s2", g, err, chain.reads)
	}

	chain.reads, chain.publish = nil, moveGoal("s2", "s3")
	g, err = a.recordedGoalOf(ctx, "s1")
	if err != nil || g == nil || g.Goal != "ship it" || g.Status != agentconfig.GoalActive || !g.read.Equal(time.Unix(2000, 0)) {
		t.Fatalf("recordedGoalOf after publish = (%+v, %v); want updated goal at continuation", g, err)
	}
	if !slices.Equal(chain.reads, []string{"s2", "s3"}) {
		t.Errorf("goal reads = %v, want [s2 s3]", chain.reads)
	}

	chain.reads, chain.publish = nil, moveGoal("s3", "s4")
	shown := a.goalShown(runFor("s1"))
	if shown.GetText() != "ship it" || shown.GetSessionId() != "s4" || !slices.Equal(chain.reads, []string{"s3", "s4"}) {
		t.Errorf("goalShown = %v after reads %v, want goal from s4", shown, chain.reads)
	}
}

// Verify that cyclic tip chains terminate cleanly at the last visited session.
func TestGoalReadStopsOnAChainThatLeadsBack(t *testing.T) {
	first, err := json.Marshal(goalState{Goal: "first", Status: agentconfig.GoalActive, Created: time.Unix(1000, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(goalState{Goal: "second", Status: agentconfig.GoalActive, Created: time.Unix(1000, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	chain := &goalChain{tips: map[string]string{"s1": "s2", "s2": "s1"}, goals: map[string]json.RawMessage{"s1": first, "s2": second}}
	g, err := goalAgent(t, chain).recordedGoalOf(t.Context(), "s1")
	if err != nil || g == nil || g.Goal != "first" || !slices.Equal(chain.reads, []string{"s2", "s1"}) {
		t.Fatalf("recordedGoalOf on cycle = (%+v, %v), reads = %v; want goal from s1", g, err, chain.reads)
	}
}

// goalFolders is a mock store mapping working directories to sessions and optionally simulating store errors.
type goalFolders struct {
	sessions.Store
	in      map[string][]*sessionsv1.Session
	failing bool
}

func (g *goalFolders) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": g}
}

func (g *goalFolders) Holding(_ context.Context, f *sessionsv1.Filter, _ string) ([]*sessionsv1.Session, error) {
	if g.failing {
		return nil, errors.New("store is busy")
	}
	return g.in[f.GetDirectory()], nil
}

func (g *goalFolders) Bare(context.Context, *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return nil, false, errors.New("store is busy")
}

// Verify that GoalTrees holds worktrees only while an active goal exists or when the store is unreadable.
func TestATreeAnActiveGoalWorksInStays(t *testing.T) {
	ctx := t.Context()
	tree := t.TempDir()
	goal := func(status string) *sessionsv1.Session {
		t.Helper()
		data, err := json.Marshal(map[string]goalState{goalKey: {Goal: "ship it", Status: status, Created: time.Unix(1000, 0).UTC()}})
		if err != nil {
			t.Fatal(err)
		}
		return &sessionsv1.Session{Id: "s-" + status, Profile: "default", ModelConfig: string(data)}
	}
	store := &goalFolders{in: map[string][]*sessionsv1.Session{}}
	holds := goalAgent(t, store).GoalTrees().Hooks().Holds
	if why := holds(ctx, tree); why != "" {
		t.Errorf("Holds = %q for empty directory, want empty", why)
	}
	resolved := fsx.Resolved(tree)
	store.in[resolved] = []*sessionsv1.Session{goal(agentconfig.GoalPaused), goal(agentconfig.GoalDone), goal(agentconfig.GoalCleared),
		{Id: "s-plain", Profile: "default"}}
	if why := holds(ctx, tree); why != "" {
		t.Errorf("Holds = %q for inactive goals, want empty", why)
	}
	store.in[resolved] = append(store.in[resolved], goal(agentconfig.GoalActive))
	if why := holds(ctx, tree); why != "goal" {
		t.Errorf("Holds = %q for active goal, want \"goal\"", why)
	}
	store.failing = true
	if why := holds(ctx, tree); why != "unreadable" {
		t.Errorf("Holds = %q on store error, want \"unreadable\"", why)
	}
}

// Verify that parseContract files each known line prefix under its contract field and keeps every other line in the headline, and that
// replyObject finds the object a judge reply wraps in other text.
func TestGoalContractFieldsAndJudgeObjects(t *testing.T) {
	headline, contract := parseContract("Ship the fix\nGoal: tests pass\nVerify: make test is green\nMust not: touch the API\n" +
		"Scope: server only\nGive up when: CI is down\nNote: keep it short\nDone:")
	if want := "Ship the fix Note: keep it short Done:"; headline != want {
		t.Errorf("headline = %q, want %q", headline, want)
	}
	want := goalContract{Outcome: "tests pass", Verification: "make test is green", Constraints: "touch the API", Boundaries: "server only",
		StopWhen: "CI is down"}
	if contract != want {
		t.Errorf("contract = %+v, want %+v", contract, want)
	}
	if got := replyObject(`The verdict is {"done": true} as checked.`); got == nil || got["done"] != true {
		t.Errorf("replyObject(wrapped object) = %v, want done", got)
	}
	if got := replyObject("no object here"); got != nil {
		t.Errorf("replyObject(plain text) = %v, want nil", got)
	}
}
