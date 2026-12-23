package contexts_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// openWait bounds test synchronization checks for operations that should complete immediately.
const openWait = 30 * time.Second

// gateEngine blocks Bind for session gate.held until gate.release is closed, tracking bind and end state.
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

// gateKind registers test engines and counts instantiations.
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

// openRig creates a test Contexts coordinator with gateKind registered and returns an Env factory.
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

// within runs call in a goroutine and fails the test if it blocks past openWait.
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
		t.Fatalf("%s blocked while another session's engine was binding", what)
	}
}

// opened records the Engine returned by Open and whether Bind had completed at return time.
type opened struct {
	engine contexts.Engine
	bound  bool
}

// openAside invokes host.Open in a goroutine and sends the result to the returned channel.
func openAside(host *contexts.Contexts, env *contexts.Env) <-chan opened {
	done := make(chan opened, 1)
	go func() {
		engine := host.Open(env)
		held, _ := engine.(*gateEngine)
		done <- opened{engine: engine, bound: held != nil && held.bound.Load()}
	}()
	return done
}

// openReturned waits for openAside to finish or fails on timeout.
func openReturned(t *testing.T, done <-chan opened) opened {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(openWait):
		t.Fatal("Open timed out waiting for engine initialization")
	}
	return opened{}
}

// Opening, looking up, and closing other sessions do not block while one session's engine is binding.
func TestOpeningOneSessionsEngineHoldsUpNoOtherSession(t *testing.T) {
	t.Parallel()
	host, gate, env := openRig(t, "s1")
	first := openAside(host, env("s1"))
	select {
	case <-gate.binding:
	case <-time.After(openWait):
		t.Fatal("s1 engine never started Bind")
	}
	var other contexts.Engine
	within(t, "Open on another session", func() { other = host.Open(env("s2")) })
	if engine, ok := other.(*gateEngine); !ok || !engine.bound.Load() {
		t.Fatalf("Open(s2) returned %v, want bound engine", other)
	}
	within(t, "Engine lookup on another session", func() {
		if found := host.Engine("s2"); found != other {
			t.Errorf("Engine(s2) = %v, want %v", found, other)
		}
	})
	within(t, "Engine lookup on missing session", func() {
		if found := host.Engine("s3"); found != nil {
			t.Errorf("Engine(s3) = %v, want nil", found)
		}
	})
	within(t, "Close on another session", func() { host.Close("s2", nil) })
	if !other.(*gateEngine).ended.Load() {
		t.Error("Close(s2) did not call End")
	}
	gate.free()
	if got := openReturned(t, first); !got.bound {
		t.Errorf("Open(s1) returned unbound engine")
	}
}

// Concurrent Open and Engine calls for the same session block until the first Open finishes binding and return the same bound engine.
func TestASecondOpenOfTheSameSessionWaitsForTheFirst(t *testing.T) {
	t.Parallel()
	host, gate, env := openRig(t, "s1")
	first := openAside(host, env("s1"))
	select {
	case <-gate.binding:
	case <-time.After(openWait):
		t.Fatal("s1 engine never started Bind")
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
		t.Errorf("engines = %v, %v, %v, want single shared instance", one.engine, two.engine, looked.engine)
	}
	if !two.bound || !looked.bound {
		t.Errorf("second Open bound=%v, Engine bound=%v before Bind completed", two.bound, looked.bound)
	}
	if made := gate.made.Load(); made != 1 {
		t.Errorf("created %d engines for s1, want 1", made)
	}
}
