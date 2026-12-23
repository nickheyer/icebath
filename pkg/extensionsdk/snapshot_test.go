package extensionsdk

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type keptEngine struct {
	EngineBase
	mu       sync.Mutex
	taken    int
	restored map[int]int
}

func (e *keptEngine) Due(context.Context, int) (bool, string, error) { return false, "", nil }

func (e *keptEngine) Compress(_ context.Context, _ *EngineEnv, request *EngineRequest) (*EngineResult, error) {
	return &EngineResult{Messages: request.GetMessages()}, nil
}

func (e *keptEngine) State() *EngineState { return &EngineState{} }

func (e *keptEngine) Snapshot(context.Context) (func(), error) {
	e.mu.Lock()
	e.taken++
	taken := e.taken
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.restored[taken]++
	}, nil
}

func (e *keptEngine) putBack(taken int) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restored[taken]
}

// Verify the newest snapshot remains restorable across multiple aborted attempts until superseded or ended.
func TestTheNewestSnapshotOfAnEngineCanBePutBackAgain(t *testing.T) {
	t.Parallel()
	engine := &keptEngine{restored: map[int]int{}}
	bound, err := ContextEngine{Name: "acme-engine", Title: "Acme engine", Snapshots: true,
		New: func(context.Context, *EngineEnv) (Engine, error) { return engine, nil }}.bind()
	if err != nil {
		t.Fatal(err)
	}
	ask := func(request proto.Message) (proto.Message, error) { return bound.serve(t.Context(), request) }
	answer, err := ask(&protocolv1.EngineOpen{Env: &EngineEnv{Session: "s1"}})
	if err != nil {
		t.Fatal(err)
	}
	handle := answer.(*protocolv1.EngineOpened).GetHandle()
	snapshot := func() string {
		t.Helper()
		taken, err := ask(&protocolv1.EngineSnapshot{Handle: handle})
		if err != nil {
			t.Fatal(err)
		}
		return taken.(*protocolv1.EngineSnapshotted).GetSnapshot()
	}
	restore := func(snapshot string) {
		_, _ = ask(&protocolv1.EngineRestore{Handle: handle, Snapshot: snapshot})
	}
	first := snapshot()
	for range 3 {
		restore(first)
	}
	if n := engine.putBack(1); n != 3 {
		t.Errorf("newest snapshot restored %d times, want 3", n)
	}
	second := snapshot()
	restore(first)
	restore(second)
	restore(second)
	if older, newest := engine.putBack(1), engine.putBack(2); older != 3 || newest != 2 {
		t.Errorf("after newer snapshot: older restored %d times (want 3), newest restored %d times (want 2)", older, newest)
	}
	if _, err := ask(&protocolv1.EngineEnd{Handle: handle}); err != nil {
		t.Fatal(err)
	}
	restore(second)
	if n := engine.putBack(2); n != 2 {
		t.Errorf("ended engine snapshot restored %d times, want 2", n)
	}
}
