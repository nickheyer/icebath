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

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// An owner that sends nothing and knows every session at generation 0 on no route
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

// A host with no settings, catalog or knower, which its scheduler alone needs none of
func scheduling(t *testing.T) *Host {
	t.Helper()
	h := New(context.Background(), nil, nil, nil, quietOwner{})
	t.Cleanup(h.Close)
	return h
}

// How long a test waits for something that is due now before it gives up: far longer than any pause of a loaded machine
const patience = 30 * time.Second

// Waits until the condition holds, failing once patience ran out. It returns as soon as the condition holds
func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !holds(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
	}
}

// Waits for the channel to close or yield, failing once patience ran out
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

// The goroutines of the process running a scheduler loop, and those a scheduler loop started for an action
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
		if strings.Contains(g, "promptcache.(*Host).loop(") && !strings.Contains(g, "created by github.com/nickheyer/icebath/v2/internal/promptcache.(*Host).loop") {
			loops++
		}
		if strings.Contains(g, "created by github.com/nickheyer/icebath/v2/internal/promptcache.(*Host).loop") {
			actions++
		}
	}
	return loops, actions
}

// One goroutine schedules every action of a host however many are queued, no action runs before it is due, and the goroutine is gone once
// the host closed
func TestTheSchedulerIsOneGoroutine(t *testing.T) {
	eventually(t, "the end of every earlier host", func() bool { loops, actions := schedulerGoroutines(); return loops == 0 && actions == 0 })
	h := New(context.Background(), nil, nil, nil, quietOwner{})
	// A failure below still ends the host's loop, which the tests after this one count
	defer h.Close()
	far := time.Now().Add(time.Hour)
	for range 50 {
		if h.at(far, func(context.Context, *ticket) {}) == nil {
			t.Fatal("an action was refused before the host closed")
		}
	}
	// The loop shows in the stacks once it first ran, which a busy machine can put off
	eventually(t, "one scheduler loop and no action for fifty queued", func() bool {
		loops, actions := schedulerGoroutines()
		return loops == 1 && actions == 0
	})
	h.Close()
	eventually(t, "the end of the closed host's scheduler", func() bool { loops, actions := schedulerGoroutines(); return loops == 0 && actions == 0 })
}

// The queue holds the earliest action first, whatever order they were queued in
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
			t.Fatalf("action %d came out of the queue where %d was due first", got, want)
		}
	}
}

// Each action fires once and never before its due moment; one already due fires at once, ahead of the timer set for a later one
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
		if f := arrives(t, "a due action", got); f.at.Before(f.when) {
			t.Fatalf("an action fired %s before its time", f.when.Sub(f.at))
		}
	}
	later := make(chan struct{})
	h.at(time.Now().Add(time.Hour), func(context.Context, *ticket) { close(later) })
	now := make(chan struct{})
	h.at(time.Now().Add(-time.Minute), func(context.Context, *ticket) { close(now) })
	arrives(t, "the action already due", now)
	select {
	case <-later:
		t.Fatal("an action an hour away fired")
	default:
	}
}

// An action taken out of the queue is gone from it, and one that fired can no longer be taken out
func TestADroppedActionLeavesTheQueue(t *testing.T) {
	h := scheduling(t)
	var dropped atomic.Bool
	queued := h.at(time.Now().Add(time.Hour), func(context.Context, *ticket) { dropped.Store(true) })
	if !h.drop(queued) || h.drop(queued) || h.drop(nil) {
		t.Fatal("a queued action could not be dropped once, or was dropped twice")
	}
	h.timers.Lock()
	left := len(h.queue)
	h.timers.Unlock()
	if left != 0 || queued.index != -1 {
		t.Fatalf("a dropped action stays in the queue: %d queued", left)
	}
	ran := make(chan *ticket, 1)
	kept := h.at(time.Now().Add(-time.Second), func(_ context.Context, t *ticket) { ran <- t })
	if fired := arrives(t, "the action left in the queue", ran); fired != kept {
		t.Fatal("the action that fired is not its own ticket")
	}
	if dropped.Load() || h.drop(kept) {
		t.Fatal("a dropped action fired, or an action that fired was taken out of the queue")
	}
}

// Close cancels the context of a running action and waits until it returns; the scheduler is gone after it, nothing queued fires, and
// nothing can be queued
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
	arrives(t, "the start of the due action", started)
	h.Close()
	if !returned.Load() {
		t.Fatal("Close returned before the running action did")
	}
	if h.at(time.Now().Add(-time.Second), func(context.Context, *ticket) { late.Store(true) }) != nil {
		t.Fatal("an action was queued on a closed host")
	}
	eventually(t, "the end of the closed host's scheduler", func() bool { loops, _ := schedulerGoroutines(); return loops == 0 })
	if late.Load() {
		t.Fatal("an action fired after Close")
	}
	// Closing again is safe
	h.Close()
}

// A chat dropped or closed with its host ends its keep-alives and its edge entry, and its host keeps nothing of it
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
		t.Fatal("a session's chat is made twice")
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
		t.Fatalf("a dropped chat leaves %d actions queued", queued)
	}
	if h.Chat("b") == c {
		t.Fatal("a dropped chat is handed out again")
	}
}
