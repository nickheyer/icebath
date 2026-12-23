package server

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// memoryService stubs the profile memory service, returning answer(ctx, call) for each checkpoint request.
type memoryService struct {
	mu     sync.Mutex
	asked  int
	answer func(ctx context.Context, call int) (string, error)
	// Closed and replaced on every checkpoint request.
	came chan struct{}
}

func (m *memoryService) checkpoint(ctx context.Context, _ *config.Config, _ string, _ []*sessionsv1.Message, _ bool) (string, error) {
	m.mu.Lock()
	m.asked++
	call := m.asked
	if m.came != nil {
		close(m.came)
	}
	m.came = make(chan struct{})
	m.mu.Unlock()
	return m.answer(ctx, call)
}

// asks blocks until the n-th checkpoint request arrives.
func (m *memoryService) asks(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(watchWait)
	for {
		m.mu.Lock()
		if m.came == nil {
			m.came = make(chan struct{})
		}
		asked, came := m.asked, m.came
		m.mu.Unlock()
		if asked >= n {
			return
		}
		select {
		case <-came:
		case <-deadline:
			t.Fatalf("checkpoint calls = %d, want %d", asked, n)
		}
	}
}

// calls returns the total number of checkpoint requests received.
func (m *memoryService) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

// withMemory registers service as the agent's durable memory checkpoint provider.
func withMemory(rig *ledgerRig, service *memoryService) {
	rig.a.contexts.Remembering(service.checkpoint, func(*config.Config) bool { return true })
}

// Verify that an unresponsive memory service times out inside the watchdog try and returns without blocking or running compression.
func TestAMemoryServiceThatNeverAnswersDoesNotHoldTheTurn(t *testing.T) {
	t.Parallel()
	rig, r, _ := watchRig(t, "200ms")
	clock := clocked(rig)
	release, let := releaser(t)
	var answered atomic.Bool
	service := &memoryService{answer: func(context.Context, int) (string, error) {
		<-release
		answered.Store(true)
		return "The user keeps the build green.", nil
	}}
	withMemory(rig, service)
	engine := &watchEngine{answers: map[string]watchAnswer{summaryTry: summarized("summary")}}
	done := startCompress(t.Context(), rig, r, nil, engine, compressing{trigger: "preflight", tokens: 5000})
	service.asks(t, 1)
	clock.passes(t, stallOf(rig, r))
	got := compressReturned(t, done)
	if answered.Load() {
		t.Fatal("memory service answered before compress returned")
	}
	if got.err != nil || got.out.reason != "timeout" || got.out.stored {
		t.Errorf("compress returned reason=%q stored=%v err=%v, want timeout", got.out.reason, got.out.stored, got.err)
	}
	if n := service.calls(); n != 1 {
		t.Errorf("memory service calls = %d, want 1", n)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if kinds := engine.kinds(); len(kinds) != 0 {
		t.Errorf("timed-out try proceeded to compression: %v", kinds)
	}
}

// Verify that a checkpoint resolved in the first try is reused by fallback retries, whereas a timed-out checkpoint is retried cleanly.
func TestTheRetryReusesTheCheckpointATryTook(t *testing.T) {
	t.Parallel()
	const kept = "The user keeps the build green."
	for _, c := range []struct {
		name string
		// When true, the first checkpoint blocks until the test finishes.
		held     bool
		kinds    []string
		memories []string
		calls    int
	}{
		{name: "the first try took it", kinds: []string{summaryTry, entryTry}, memories: []string{kept, kept}, calls: 1},
		{name: "the first try was given up taking it", held: true, kinds: []string{entryTry}, memories: []string{kept}, calls: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rig, r, _ := watchRig(t, "200ms")
			clock := clocked(rig)
			release, let := releaser(t)
			service := &memoryService{answer: func(_ context.Context, call int) (string, error) {
				if c.held && call == 1 {
					<-release
					return "A checkpoint that came too late.", nil
				}
				return kept, nil
			}}
			withMemory(rig, service)
			engine := &watchEngine{status: contexts.Status{Window: 128000}, answers: map[string]watchAnswer{
				summaryTry: wedged(release), entryTry: summarized("summary")}}
			env := &contexts.Env{Aux: withEntry(t, rig, engine)}
			done := startCompress(t.Context(), rig, r, env, engine, compressing{trigger: "preflight", tokens: 5000})
			// Wait for the stalled phase (memory service if held, otherwise engine).
			if c.held {
				service.asks(t, 1)
			} else {
				engine.entered(t, 1)
			}
			clock.passes(t, stallOf(rig, r))
			got := compressReturned(t, done)
			if got.err != nil || !got.out.stored {
				t.Errorf("retried summary failed: reason=%q err=%v", got.out.reason, got.err)
			}
			let()
			slotsFreed(t, rig.a)
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("engine tries = %v, want %v", kinds, c.kinds)
			}
			if memories := engine.remembered(); !slices.Equal(memories, c.memories) {
				t.Errorf("engine memories = %q, want %q", memories, c.memories)
			}
			if n := service.calls(); n != c.calls {
				t.Errorf("memory service calls = %d, want %d", n, c.calls)
			}
		})
	}
}
