package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// goalChain is a store of compression chains whose sessions keep goal records: tips has the tip that Tip gives for a session, the session
// itself when it has none, goals has the goal record each session holds, and reads has the sessions whose record was read, in order. The
// next read runs publish first, once, the way compression publishes a continuation and moves the goal onto it between finding the tip
// and the read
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

// held returns the goal record the session holds, after the publish that waits for the next read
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

// moveGoal returns the publish of the continuation to after from: from and every session whose tip was from lead to it, and the goal of
// from moves onto it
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

// goalAgent returns an agent of the profile default over the store
func goalAgent(t *testing.T, store sessions.Registrant) *Agent {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}
}

// The goal of a conversation is read at the tip of its compression chain. A continuation that compression publishes between finding the
// tip and the read moves the goal off the session read, so the read is made again at the continuation, for the goal the agent works on
// and for the goal its windows show alike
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
		t.Fatalf("the goal at the tip read %+v, %v from %v, want it read once at s2", g, err, chain.reads)
	}

	chain.reads, chain.publish = nil, moveGoal("s2", "s3")
	g, err = a.recordedGoalOf(ctx, "s1")
	if err != nil || g == nil || g.Goal != "ship it" || g.Status != agentconfig.GoalActive || !g.read.Equal(time.Unix(2000, 0)) {
		t.Fatalf("the goal a publish moved read %+v, %v, want it read where it moved", g, err)
	}
	if !slices.Equal(chain.reads, []string{"s2", "s3"}) {
		t.Errorf("the goal was read at %v, want s2 and then the continuation s3", chain.reads)
	}

	chain.reads, chain.publish = nil, moveGoal("s3", "s4")
	shown := a.goalShown(runFor("s1"))
	if shown.GetText() != "ship it" || shown.GetSessionId() != "s4" || !slices.Equal(chain.reads, []string{"s3", "s4"}) {
		t.Errorf("the windows were shown %v after reads of %v, want the goal of s4", shown, chain.reads)
	}
}

// A chain whose tips lead back to a session read before ends with the read made last, so the read of the goal stops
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
		t.Fatalf("the goal on a chain that leads back read %+v, %v from %v, want the goal of s1, read last", g, err, chain.reads)
	}
}

// goalFolders is a store whose sessions work in folders: in has the sessions each folder holds, and failing makes every listing fail
// the way a busy store does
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
		return nil, errors.New("the store is busy")
	}
	return g.in[f.GetDirectory()], nil
}

func (g *goalFolders) Bare(context.Context, *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return nil, false, errors.New("the store is busy")
}

// A worktree stays while a session working in it holds an active goal, also one found under the path the tree's path resolves to, and
// nothing holds it once every goal there is paused, done or cleared. A store that can't list the sessions keeps the tree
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
		t.Errorf("a tree no session works in is held for %q, want nothing to hold it", why)
	}
	resolved := fsx.Resolved(tree)
	store.in[resolved] = []*sessionsv1.Session{goal(agentconfig.GoalPaused), goal(agentconfig.GoalDone), goal(agentconfig.GoalCleared),
		{Id: "s-plain", Profile: "default"}}
	if why := holds(ctx, tree); why != "" {
		t.Errorf("a tree whose goals are paused, done or cleared is held for %q, want nothing to hold it", why)
	}
	store.in[resolved] = append(store.in[resolved], goal(agentconfig.GoalActive))
	if why := holds(ctx, tree); why != "goal" {
		t.Errorf("a tree an active goal works in is held for %q, want goal", why)
	}
	store.failing = true
	if why := holds(ctx, tree); why != "unreadable" {
		t.Errorf("a tree whose sessions the store can't list is held for %q, want unreadable", why)
	}
}
