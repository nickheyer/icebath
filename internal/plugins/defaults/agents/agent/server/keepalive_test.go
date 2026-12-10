package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// keepRoute is the test route used for keep-alive accounting tests.
var keepRoute = provider.Route{Provider: "acme", Model: "a1", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions}

// stalledUsage wraps a sessions.Store to block QueueUsage until ctx cancels while stalling is true.
type stalledUsage struct {
	sessions.Store
	stalling atomic.Bool
	queued   chan string
}

func (s *stalledUsage) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *stalledUsage) QueueUsage(ctx context.Context, id string, delta sessions.UsageDelta) error {
	if !s.stalling.Load() {
		return s.Store.QueueUsage(ctx, id, delta)
	}
	s.queued <- id
	<-ctx.Done()
	return ctx.Err()
}

// TestAKeepAliveIsBookedAfterTheAgentStops verifies that keep-alive usage is recorded under cacheWarmTask even after the agent context cancels.
func TestAKeepAliveIsBookedAfterTheAgentStops(t *testing.T) {
	rig := ledgered(t, false)
	rig.run(t)
	rig.a.cancel()
	usage := provider.Usage{Input: 120, Output: 1, CacheRead: 4000}
	cacheOwner{a: rig.a}.Account(rig.id, keepRoute, usage, "", nil)
	ctx := context.Background()
	if !rig.store.FlushUsage(ctx, within) {
		t.Fatal("usage queue did not drain")
	}
	byTask, err := rig.store.UsageByTask(ctx, rig.id)
	if err != nil {
		t.Fatal(err)
	}
	booked := byTask[cacheWarmTask]
	if booked.Calls != 1 || booked.Tokens.Input != 120 || booked.Tokens.Output != 1 || booked.Tokens.CacheRead != 4000 {
		t.Errorf("keep-alive usage = %+v, want 1 call with 120 input, 1 output, and 4000 cache-read tokens", booked)
	}
}

// TestAStoreThatNeverAnswersDoesNotHoldTheBooking verifies that Account returns within accountWait even when QueueUsage stalls.
func TestAStoreThatNeverAnswersDoesNotHoldTheBooking(t *testing.T) {
	held := accountWait
	accountWait = 20 * time.Millisecond
	t.Cleanup(func() { accountWait = held })
	rig := ledgered(t, false)
	plain, err := rig.a.store()
	if err != nil {
		t.Fatal(err)
	}
	stalled := &stalledUsage{Store: plain, queued: make(chan string, 8)}
	rig.a.sessions.Register(stalled)
	rig.run(t)
	stalled.stalling.Store(true)
	defer stalled.stalling.Store(false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cacheOwner{a: rig.a}.Account(rig.id, keepRoute, provider.Usage{Input: 120, Output: 1}, "", nil)
	}()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatal("Account blocked past accountWait")
	}
	select {
	case id := <-stalled.queued:
		if id != rig.id {
			t.Errorf("queued usage for session %q, want %q", id, rig.id)
		}
	default:
		t.Error("Account returned without calling QueueUsage")
	}
}
