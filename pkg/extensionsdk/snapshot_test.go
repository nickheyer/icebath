package extensionsdk

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// keptEngine is a context engine of an extension that keeps snapshots, and counts how often each snapshot it took, by its number from 1,
// was put back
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

// putBack returns how often the snapshot of the number was put back
func (e *keptEngine) putBack(taken int) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restored[taken]
}

// The newest snapshot of an engine stays until the next snapshot or the engine's end, so icebath, which puts it back after every try of a
// compression it gives up, puts it back as often as it asks; an older snapshot and one of an ended engine put back nothing (RV4 fault 12:
// the SDK deleted a snapshot the first time it was restored, while watched restores after every try it gives up)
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
		t.Errorf("the newest snapshot was put back %d times of the 3 it was asked for", n)
	}
	second := snapshot()
	restore(first)
	restore(second)
	restore(second)
	if older, newest := engine.putBack(1), engine.putBack(2); older != 3 || newest != 2 {
		t.Errorf("after a newer snapshot the older one was put back %d times, not still 3, and the newest %d times, not 2", older, newest)
	}
	if _, err := ask(&protocolv1.EngineEnd{Handle: handle}); err != nil {
		t.Fatal(err)
	}
	restore(second)
	if n := engine.putBack(2); n != 2 {
		t.Errorf("the snapshot of an ended engine was put back once more, %d times in all", n)
	}
}
