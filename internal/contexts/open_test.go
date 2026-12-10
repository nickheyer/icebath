package contexts_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// openWait is how long a test waits for what must happen at once before it fails. It only fails a test, it never paces one
const openWait = 30 * time.Second

// gateEngine is a context engine whose binding to the session the gate holds tells binding it began and holds until the gate is freed,
// and which keeps whether it took its env and whether it ended. Every method of the engine's contract is its own
type gateEngine struct {
	gate  *gateKind
	bound atomic.Bool
	ended atomic.Bool
}

func (e *gateEngine) Bind(env *contexts.Env) {
	if env.Session == e.gate.held {
		e.gate.binding <- env.Session
		<-e.gate.release
	}
	e.bound.Store(true)
}

func (e *gateEngine) Turn([]*sessionsv1.Message)              {}
func (e *gateEngine) Observe(*provider.Usage) bool            { return false }
func (e *gateEngine) Due(context.Context, int) (bool, string) { return false, "" }
func (e *gateEngine) Defer(int) bool                          { return false }
func (e *gateEngine) Maintain([]*sessionsv1.Message) bool     { return false }
func (e *gateEngine) Compressible([]*sessionsv1.Message) bool { return true }

func (e *gateEngine) Compress(_ context.Context, _ *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	return &contexts.Result{Messages: request.Messages}, nil
}

func (e *gateEngine) Prune(_ context.Context, _ *contexts.Env, messages []*sessionsv1.Message, _ int, _ contexts.Pruning) (
	[]*sessionsv1.Message, int, map[string]any) {
	return messages, 0, nil
}

func (e *gateEngine) Pruned(bool, bool) {}

func (e *gateEngine) Select(_, _ []*sessionsv1.Message, _ *sessionsv1.Message, _ int) []*sessionsv1.Message {
	return nil
}

func (e *gateEngine) Prepare(context.Context, *contexts.Env, []*sessionsv1.Message, string) {}

func (e *gateEngine) Finished(context.Context, *contexts.Env, []*sessionsv1.Message) (*contexts.Result, error) {
	return nil, nil
}

func (e *gateEngine) Announce(_, text string) string         { return text }
func (e *gateEngine) Settled(contexts.Outcome)               {}
func (e *gateEngine) TimedOut(string, string, time.Duration) {}
func (e *gateEngine) Compressed(string, string)              {}
func (e *gateEngine) Start(*contexts.Env)                    {}
func (e *gateEngine) End([]*sessionsv1.Message)              { e.ended.Store(true) }
func (e *gateEngine) Status() contexts.Status                { return contexts.Status{} }

// gateKind is the kind of engine the test registers: it counts the engines it made, and holds the binding of each to the session held
// until it is freed
type gateKind struct {
	held    string
	binding chan string
	release chan struct{}
	free    func()
	made    atomic.Int32
}

func (k *gateKind) Kinds() []contexts.Kind {
	return []contexts.Kind{{Name: "acme-engine", Title: "Acme engine", New: func() contexts.Engine {
		k.made.Add(1)
		return &gateEngine{gate: k}
	}}}
}

// openRig returns the context host of settings of the test's own with the gate's kind as its only kind, whose engines' binding to the
// session held holds until the gate is freed, at the latest as the test ends, and the env of a session of those settings
func openRig(t *testing.T, held string) (*contexts.Contexts, *gateKind, func(session string) *contexts.Env) {
	t.Helper()
	cfg := config.New(t.TempDir())
	host := contexts.New(cfg, &tools.Registry{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	gate := &gateKind{held: held, binding: make(chan string, 8), release: make(chan struct{})}
	gate.free = sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(gate.free)
	host.Register(gate)
	settings := cfg.In("default")
	return host, gate, func(session string) *contexts.Env { return &contexts.Env{Config: settings, Session: session} }
}

// within runs the call on a goroutine of its own and fails the test when it does not return
func within(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(openWait):
		t.Fatalf("%s did not return while the engine of another session took its env", what)
	}
}

// opened is what one Open returned, with whether the engine had taken its env by the time it was returned
type opened struct {
	engine contexts.Engine
	bound  bool
}

// openAside runs Open on a goroutine of its own and returns what it returns once it does
func openAside(host *contexts.Contexts, env *contexts.Env) <-chan opened {
	done := make(chan opened, 1)
	go func() {
		engine := host.Open(env)
		held, _ := engine.(*gateEngine)
		done <- opened{engine: engine, bound: held != nil && held.bound.Load()}
	}()
	return done
}

// openReturned waits for an Open to return, failing the test when it does not
func openReturned(t *testing.T, done <-chan opened) opened {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(openWait):
		t.Fatal("Open did not return once the engine took its env")
	}
	return opened{}
}

// While the engine of one session takes its env, which reads the session's store, every other session's engine opens, is found and closes
// at once: the host's lock is let go across the binding (RV4 fault 14: Contexts.Open held the lock every session shares across Bind and
// Start; a per-entry ready channel lets the binding run with the lock released)
func TestOpeningOneSessionsEngineHoldsUpNoOtherSession(t *testing.T) {
	t.Parallel()
	host, gate, env := openRig(t, "s1")
	first := openAside(host, env("s1"))
	select {
	case <-gate.binding:
	case <-time.After(openWait):
		t.Fatal("the engine of s1 never began to take its env")
	}
	var other contexts.Engine
	within(t, "Open of another session", func() { other = host.Open(env("s2")) })
	if engine, ok := other.(*gateEngine); !ok || !engine.bound.Load() {
		t.Fatalf("Open of another session returned %v, not an engine that took its env", other)
	}
	within(t, "Engine of another session", func() {
		if found := host.Engine("s2"); found != other {
			t.Errorf("Engine of another session found %v, not the engine Open made", found)
		}
	})
	within(t, "Engine of a session that runs none", func() {
		if found := host.Engine("s3"); found != nil {
			t.Errorf("Engine of a session that runs none found %v", found)
		}
	})
	within(t, "Close of another session", func() { host.Close("s2", nil) })
	if !other.(*gateEngine).ended.Load() {
		t.Error("Close of another session did not end its engine")
	}
	gate.free()
	if got := openReturned(t, first); !got.bound {
		t.Errorf("Open of s1 returned an engine that had not taken its env")
	}
}

// A second Open of the session whose engine takes its env waits for it and gets the same engine, bound, as does a look for the session's
// engine meanwhile: the kind makes one engine of the session, never a second (RV4 fault 14: whoever asks for an engine while it takes its
// first env waits for it)
func TestASecondOpenOfTheSameSessionWaitsForTheFirst(t *testing.T) {
	t.Parallel()
	host, gate, env := openRig(t, "s1")
	first := openAside(host, env("s1"))
	select {
	case <-gate.binding:
	case <-time.After(openWait):
		t.Fatal("the engine of s1 never began to take its env")
	}
	second := openAside(host, env("s1"))
	found := make(chan opened, 1)
	go func() {
		engine := host.Engine("s1")
		held, _ := engine.(*gateEngine)
		found <- opened{engine: engine, bound: held != nil && held.bound.Load()}
	}()
	gate.free()
	one, two, looked := openReturned(t, first), openReturned(t, second), openReturned(t, found)
	if one.engine == nil || two.engine != one.engine || looked.engine != one.engine {
		t.Errorf("the session's engine was %v, then %v, and found as %v, not one engine", one.engine, two.engine, looked.engine)
	}
	if !two.bound || !looked.bound {
		t.Errorf("a second Open returned the engine bound %v, and the look found it bound %v, before it took its env", two.bound, looked.bound)
	}
	if made := gate.made.Load(); made != 1 {
		t.Errorf("the kind made %d engines of the session, not one", made)
	}
}
