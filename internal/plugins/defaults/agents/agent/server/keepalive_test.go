package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Route a keep-alive of these tests went out on
var keepRoute = provider.Route{Provider: "acme", Model: "a1", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions}

// Store of the rig whose usage writer never answers while stalling is set: each delta handed to it then is told on queued, and the call
// waits until its context ends. Otherwise the store answers as it is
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

// A keep-alive answered after the agent's own context ended is still booked: its usage lands in the session's counters under the
// cache_warm task, because the booking runs on a context the stop does not end
func TestAKeepAliveIsBookedAfterTheAgentStops(t *testing.T) {
	rig := ledgered(t, false)
	rig.run(t)
	rig.a.cancel()
	usage := provider.Usage{Input: 120, Output: 1, CacheRead: 4000}
	cacheOwner{a: rig.a}.Account(rig.id, keepRoute, usage, "", nil)
	ctx := context.Background()
	if !rig.store.FlushUsage(ctx, within) {
		t.Fatal("the usage queue never drained")
	}
	byTask, err := rig.store.UsageByTask(ctx, rig.id)
	if err != nil {
		t.Fatal(err)
	}
	booked := byTask[cacheWarmTask]
	if booked.Calls != 1 || booked.Tokens.Input != 120 || booked.Tokens.Output != 1 || booked.Tokens.CacheRead != 4000 {
		t.Errorf("the keep-alive was booked as %+v, want one call of 120 input, 1 output and 4000 cache read tokens", booked)
	}
}

// A store that never answers holds the booking of a keep-alive no longer than accountWait: Account hands it the usage and returns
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
		t.Fatal("Account was still waiting on the store long past accountWait")
	}
	select {
	case id := <-stalled.queued:
		if id != rig.id {
			t.Errorf("the usage was handed to the store for %q, want %q", id, rig.id)
		}
	default:
		t.Error("Account returned without handing the usage to the store")
	}
}
