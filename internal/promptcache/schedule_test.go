package promptcache

import (
	"container/heap"
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// quietOwner is a no-op Owner stub for scheduler unit tests.
type quietOwner struct{}

func (quietOwner) Replay(context.Context, string, *provider.Sent, int) (*provider.Response, provider.Route, error) {
	return nil, provider.Route{}, context.Canceled
}

func (quietOwner) Account(string, provider.Route, provider.Usage, string, *Event) (float64, bool) {
	return 0, false
}

func (quietOwner) Witness(session string) Witness { return Witness{Session: session} }

func (quietOwner) Act(string, string) {}

func (quietOwner) Changed(string) {}

// scheduling creates a minimal Host for scheduler tests.
func scheduling(t *testing.T) *Host {
	t.Helper()
	h := New(context.Background(), nil, nil, nil, quietOwner{})
	t.Cleanup(h.Close)
	return h
}

// patience is the timeout for asynchronous assertions under CI load.
const patience = 30 * time.Second

// eventually polls until holds returns true or patience expires.
func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !holds(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
	}
}

// arrives waits for a value from ch or fails after patience.
func arrives[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(patience):
		t.Fatalf("%s never happened", what)
	}
	var zero T
	return zero
}

// schedulerGoroutines counts active Host.loop goroutines and action goroutines spawned by them.
func schedulerGoroutines() (loops, actions int) {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "promptcache.(*Host).loop(") && !strings.Contains(g, "created by github.com/lotekrelay/icebath/v2/internal/promptcache.(*Host).loop") {
			loops++
		}
		if strings.Contains(g, "created by github.com/lotekrelay/icebath/v2/internal/promptcache.(*Host).loop") {
			actions++
		}
	}
	return loops, actions
}

// Verify a single scheduler goroutine manages all queued actions and exits on Close.
func TestTheSchedulerIsOneGoroutine(t *testing.T) {
	eventually(t, "prior host goroutines to exit", func() bool { loops, actions := schedulerGoroutines(); return loops == 0 && actions == 0 })
	h := New(context.Background(), nil, nil, nil, quietOwner{})
	// Ensure Close runs on failure so subsequent goroutine checks stay clean.
	defer h.Close()
	far := time.Now().Add(time.Hour)
	for range 50 {
		if h.at(far, func(context.Context, *ticket) {}) == nil {
			t.Fatal("expected at() to succeed before Close")
		}
	}
	// Wait for the scheduler goroutine to appear in runtime stacks.
	eventually(t, "one scheduler loop with zero action goroutines", func() bool {
		loops, actions := schedulerGoroutines()
		return loops == 1 && actions == 0
	})
	h.Close()
	eventually(t, "scheduler goroutine to exit after Close", func() bool { loops, actions := schedulerGoroutines(); return loops == 0 && actions == 0 })
}

// Verify the timer heap orders tickets earliest-first regardless of insertion order.
func TestTheQueueHoldsTheEarliestActionFirst(t *testing.T) {
	h := scheduling(t)
	base := time.Now().Add(time.Hour)
	for _, minutes := range []int{3, 1, 4, 2, 5} {
		h.at(base.Add(time.Duration(minutes)*time.Minute), func(context.Context, *ticket) {})
	}
	h.timers.Lock()
	defer h.timers.Unlock()
	for want := 1; want <= 5; want++ {
		next := heap.Pop(&h.queue).(*ticket)
		if got := int(next.when.Sub(base) / time.Minute); got != want {
			t.Fatalf("popped action %d, want %d", got, want)
		}
	}
}

// Verify actions never fire early and overdue actions dispatch immediately ahead of future timers.
func TestActionsFireNeverBeforeTheirDueTime(t *testing.T) {
	h := scheduling(t)
	start := time.Now()
	type fired struct {
		when, at time.Time
	}
	got := make(chan fired, 3)
	for _, n := range []int{3, 1, 2} {
		when := start.Add(time.Duration(n) * 10 * time.Millisecond)
		h.at(when, func(_ context.Context, _ *ticket) { got <- fired{when: when, at: time.Now()} })
	}
	for range 3 {
		if f := arrives(t, "due action", got); f.at.Before(f.when) {
			t.Fatalf("action fired %s early", f.when.Sub(f.at))
		}
	}
	later := make(chan struct{})
	h.at(time.Now().Add(time.Hour), func(context.Context, *ticket) { close(later) })
	now := make(chan struct{})
	h.at(time.Now().Add(-time.Minute), func(context.Context, *ticket) { close(now) })
	arrives(t, "overdue action", now)
	select {
	case <-later:
		t.Fatal("future action fired prematurely")
	default:
	}
}

// Verify drop removes pending tickets and returns false once already dropped or fired.
func TestADroppedActionLeavesTheQueue(t *testing.T) {
	h := scheduling(t)
	var dropped atomic.Bool
	queued := h.at(time.Now().Add(time.Hour), func(context.Context, *ticket) { dropped.Store(true) })
	if !h.drop(queued) || h.drop(queued) || h.drop(nil) {
		t.Fatal("unexpected drop behavior on queued ticket")
	}
	h.timers.Lock()
	left := len(h.queue)
	h.timers.Unlock()
	if left != 0 || queued.index != -1 {
		t.Fatalf("dropped ticket remained in queue: len=%d index=%d", left, queued.index)
	}
	ran := make(chan *ticket, 1)
	kept := h.at(time.Now().Add(-time.Second), func(_ context.Context, t *ticket) { ran <- t })
	if fired := arrives(t, "remaining action", ran); fired != kept {
		t.Fatal("fired ticket did not match scheduled ticket")
	}
	if dropped.Load() || h.drop(kept) {
		t.Fatal("dropped ticket fired or fired ticket was dropped")
	}
}

// Verify Close cancels active actions, waits for completion, stops the scheduler, and rejects new tickets.
func TestCloseCancelsAndWaitsAndNothingFiresAfter(t *testing.T) {
	h := New(context.Background(), nil, nil, nil, quietOwner{})
	started := make(chan struct{})
	var returned atomic.Bool
	h.at(time.Now().Add(-time.Second), func(ctx context.Context, _ *ticket) {
		close(started)
		<-ctx.Done()
		time.Sleep(10 * time.Millisecond)
		returned.Store(true)
	})
	var late atomic.Bool
	h.at(time.Now().Add(time.Hour), func(context.Context, *ticket) { late.Store(true) })
	arrives(t, "running action start", started)
	h.Close()
	if !returned.Load() {
		t.Fatal("Close returned before running action finished")
	}
	if h.at(time.Now().Add(-time.Second), func(context.Context, *ticket) { late.Store(true) }) != nil {
		t.Fatal("expected at() to return nil after Close")
	}
	eventually(t, "scheduler goroutine to exit after Close", func() bool { loops, _ := schedulerGoroutines(); return loops == 0 })
	if late.Load() {
		t.Fatal("future action fired after Close")
	}
	// Close is idempotent.
	h.Close()
}

// Verify Drop cancels scheduled edge tickets and removes the chat from Host.
func TestADroppedChatLeavesNothingQueued(t *testing.T) {
	h := scheduling(t)
	var wg sync.WaitGroup
	for _, session := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.Chat(session)
		}()
	}
	wg.Wait()
	if h.Chat("a") != h.Chat("a") {
		t.Fatal("Host.Chat returned different instances for same session")
	}
	c := h.Chat("b")
	c.mu.Lock()
	c.edge = h.at(time.Now().Add(time.Hour), c.edged)
	c.mu.Unlock()
	h.Drop("b")
	h.timers.Lock()
	queued := len(h.queue)
	h.timers.Unlock()
	if queued != 0 {
		t.Fatalf("dropped chat left %d queued actions", queued)
	}
	if h.Chat("b") == c {
		t.Fatal("expected new Chat instance after Drop")
	}
}
