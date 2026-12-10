package server

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// memoryService stands for the memory service of the profile, which a compaction asks for a checkpoint of what it is about to fold away:
// each checkpoint answers what answer gives for the number of the call, counting from 1
type memoryService struct {
	mu     sync.Mutex
	asked  int
	answer func(ctx context.Context, call int) (string, error)
	// Closed and made again each time a checkpoint is asked for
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

// asks waits until the n-th checkpoint was asked for, so the time the test then lets pass is time the try spent waiting for it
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
			t.Fatalf("%d checkpoints were asked for, not %d", asked, n)
		}
	}
}

// calls returns how many checkpoints were asked for
func (m *memoryService) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

// withMemory hands the rig's agent the memory service, one that keeps durable checkpoints
func withMemory(rig *ledgerRig, service *memoryService) {
	rig.a.contexts.Remembering(service.checkpoint, func(*config.Config) bool { return true })
}

// A memory service that never answers no longer holds the turn: its checkpoint is asked inside the try the watchdog watches, so the
// try is given up for its silence like a summary that stalls, compress returns while the checkpoint is still blocked, and the session goes
// on without a summary. The answer that comes once the try was given up starts no compression (RV4 fault 1: the checkpoint runs inside each
// try; upstream asks the memory provider inside the worker, _run_summary_phase, agent/conversation_compression.py)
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
		t.Fatal("the memory service answered before compress returned")
	}
	if got.err != nil || got.out.reason != "timeout" || got.out.stored {
		t.Errorf("a turn whose memory service never answered came to %q, stored %v (%v), not a timeout", got.out.reason, got.out.stored,
			got.err)
	}
	if n := service.calls(); n != 1 {
		t.Errorf("the memory service was asked %d times, not once", n)
	}
	transcriptHeld(t, rig)
	let()
	slotsFreed(t, rig.a)
	if kinds := engine.kinds(); len(kinds) != 0 {
		t.Errorf("the try given up while the memory service answered went on to compress: %v", kinds)
	}
}

// The checkpoint one try took serves the tries after it: a summary that stalls after the memory service answered is retried on the fallback
// entry with the same memory, and the service is not asked again. A try given up while its checkpoint was still being taken leaves the retry
// to ask for one of its own, and once its answer comes it starts no compression that would take the engine from the retry (RV4 fault 1:
// one try's answer is reused by the retries; RV4 fault 6 on the agent's side: a try given up starts no compression)
func TestTheRetryReusesTheCheckpointATryTook(t *testing.T) {
	t.Parallel()
	const kept = "The user keeps the build green."
	for _, c := range []struct {
		name string
		// The first checkpoint holds until the test ends, so the first try is given up while it is taken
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
			// The try that stalls is in the memory service where that holds it, and in the engine otherwise
			if c.held {
				service.asks(t, 1)
			} else {
				engine.entered(t, 1)
			}
			clock.passes(t, stallOf(rig, r))
			got := compressReturned(t, done)
			if got.err != nil || !got.out.stored {
				t.Errorf("the retried summary came to %q (%v), not stored", got.out.reason, got.err)
			}
			let()
			slotsFreed(t, rig.a)
			if kinds := engine.kinds(); !slices.Equal(kinds, c.kinds) {
				t.Errorf("the tries were %v, not %v", kinds, c.kinds)
			}
			if memories := engine.remembered(); !slices.Equal(memories, c.memories) {
				t.Errorf("the tries were handed the memories %q, not %q", memories, c.memories)
			}
			if n := service.calls(); n != c.calls {
				t.Errorf("the memory service was asked %d times, not %d", n, c.calls)
			}
		})
	}
}
