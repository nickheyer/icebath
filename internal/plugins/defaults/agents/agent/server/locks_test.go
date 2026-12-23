package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// countingLocks wraps a Coordination store to count lock renewals and inject errors.
type countingLocks struct {
	authority.Coordination
	mu       sync.Mutex
	renewals int
	fail     error
	landed   chan struct{}
}

func (c *countingLocks) RefreshCompressionLock(ctx context.Context, session, holder string, ttl time.Duration) (bool, error) {
	c.mu.Lock()
	c.renewals++
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		return false, fail
	}
	kept, err := c.Coordination.RefreshCompressionLock(ctx, session, holder, ttl)
	if kept && c.landed != nil {
		c.landed <- struct{}{}
	}
	return kept, err
}

// counted returns the number of RefreshCompressionLock calls.
func (c *countingLocks) counted() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewals
}

// lockHolder returns the current compression lock holder for the rig session, or empty.
func lockHolder(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	holder, err := rig.store.Coordination().CompressionLockHolder(t.Context(), rig.id)
	if err != nil {
		t.Fatal(err)
	}
	return holder
}

// TestCompressionLockNamesThisProcessAndTheSummary verifies that compressionOf sets a holder identifying the process, session, and
// summary, and releases it cleanly (upstream _compression_lock_holder, agent/conversation_compression.py:1637, and
// tests/persistence_sqlite/coordination/test_compression_locks.py:84 and :151).
func TestCompressionLockNamesThisProcessAndTheSummary(t *testing.T) {
	rig := ledgered(t, false)
	l, other, err := rig.a.compressionOf(t.Context(), rig.store, rig.id)
	if err != nil || l == nil || other != "" {
		t.Fatalf("compressionOf() = (%v, %q, %v), want lock without other holder", l, other, err)
	}
	key, named := authority.HolderProcess(l.holder)
	if !named || key == "" || key != rig.a.processKey() {
		t.Errorf("HolderProcess(%q) = (%q, %v), want (%q, true)", l.holder, key, named, rig.a.processKey())
	}
	if !strings.HasPrefix(l.holder, rig.a.processKey()+":"+rig.id+":") || len(l.holder) <= len(rig.a.processKey()+":"+rig.id+":") {
		t.Errorf("holder %q missing process/session/summary prefix", l.holder)
	}
	if holder := lockHolder(t, rig); holder != l.holder {
		t.Errorf("lockHolder = %q, want %q", holder, l.holder)
	}
	l.release()
	if holder := lockHolder(t, rig); holder != "" {
		t.Errorf("released lock still held by %q", holder)
	}
}

// TestASecondSummaryOfTheSessionIsDeferred verifies that a concurrent summary defers to the active lock holder until released (upstream
// test_concurrent_compression_does_not_fork_session, tests/agent/test_compression_concurrent_fork.py:589, and
// test_idle_compaction_defers_to_held_compression_lock, tests/agent/test_idle_compaction_lock_and_guards.py:119).
func TestASecondSummaryOfTheSessionIsDeferred(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	first, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || first == nil {
		t.Fatalf("first compressionOf failed: %v", err)
	}
	second, other, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || second != nil {
		t.Fatalf("second compressionOf acquired lock %v (%v), want nil", second, err)
	}
	if other != first.holder {
		t.Errorf("deferred holder = %q, want %q", other, first.holder)
	}
	first.release()
	third, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || third == nil {
		t.Fatalf("third compressionOf after release failed: %v", err)
	}
	third.release()
}

// TestReleaseLeavesALockTheSummaryDoesNotHold verifies that releasing a lock checks the holder ID so an expired summary never deletes a
// newer lock (upstream release_holder_only, agent/conversation_compression.py:2470-2487, and
// tests/persistence_sqlite/coordination/test_compression_locks.py:41).
func TestReleaseLeavesALockTheSummaryDoesNotHold(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	first, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || first == nil {
		t.Fatalf("first compressionOf failed: %v", err)
	}
	// Simulate lock expiration/reclaim before acquiring the second lock.
	if err := rig.store.Coordination().ReleaseCompressionLock(ctx, rig.id, first.holder); err != nil {
		t.Fatal(err)
	}
	second, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || second == nil {
		t.Fatalf("second compressionOf failed: %v", err)
	}
	first.release()
	if holder := lockHolder(t, rig); holder != second.holder {
		t.Errorf("lockHolder after stale release = %q, want %q", holder, second.holder)
	}
	second.release()
}

// TestReleaseRunsAfterTheContextEnded verifies that release succeeds even after the summary context is cancelled (upstream
// test_fence_cancelled_compression_leaves_lock_reacquirable, tests/agent/test_compression_concurrent_fork.py:718).
func TestReleaseRunsAfterTheContextEnded(t *testing.T) {
	rig := ledgered(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	l, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || l == nil {
		t.Fatalf("compressionOf failed: %v", err)
	}
	cancel()
	l.release()
	if holder := lockHolder(t, rig); holder != "" {
		t.Fatalf("lockHolder after cancelled release = %q, want empty", holder)
	}
	next, _, err := rig.a.compressionOf(t.Context(), rig.store, rig.id)
	if err != nil || next == nil {
		t.Fatalf("next compressionOf failed: %v", err)
	}
	next.release()
}

// TestLockRenewalStaysWithinOneLifetime verifies that lockRenewal bounds renewal intervals and missed-renewal limits within one TTL
// (upstream test_lease_refresher_failure_window_is_bounded_by_ttl, tests/agent/test_compression_concurrent_fork.py:1530).
func TestLockRenewalStaysWithinOneLifetime(t *testing.T) {
	for _, ttl := range []time.Duration{authority.CompressionLockTTL, 10 * time.Second, time.Second, 500 * time.Millisecond, 2 * time.Hour} {
		every, most := lockRenewal(ttl)
		if every < time.Second || every > time.Minute || (every != ttl/2 && every != time.Second && every != time.Minute) {
			t.Errorf("lockRenewal(%s) interval = %s", ttl, every)
		}
		if most != max(1, int(ttl/every)) || most < 1 {
			t.Errorf("lockRenewal(%s) misses=%d every=%s", ttl, most, every)
		}
		if most > 1 && time.Duration(most)*every > ttl {
			t.Errorf("lockRenewal(%s) total window %s exceeds TTL", ttl, time.Duration(most)*every)
		}
	}
	if every, most := lockRenewal(authority.CompressionLockTTL); every != time.Minute || most != 5 {
		t.Errorf("lockRenewal(CompressionLockTTL) = (%s, %d), want (1m, 5)", every, most)
	}
}

// TestKeepRenewsAndStopsAfterTheMissLimit verifies that keep renews held locks and stops after reaching the consecutive miss limit without
// cancelling the summary (upstream _CompressionLockLeaseRefresher._run, agent/conversation_compression.py:1826-1850).
func TestKeepRenewsAndStopsAfterTheMissLimit(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	coordination := rig.store.Coordination()
	holder := authority.LeaseHolder(rig.a.processKey(), rig.id+":renewed")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, holder, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("TryCompressionLock failed: %v", err)
	}
	counting := &countingLocks{Coordination: coordination, landed: make(chan struct{})}
	held := newSummaryLock(ctx, counting, rig.id, holder)
	go held.keep(0, 3)
	for range 3 {
		<-counting.landed
	}
	held.end(nil)
	go func() {
		for range counting.landed {
		}
	}()
	<-held.done
	close(counting.landed)
	if lockHolder(t, rig) != holder {
		t.Fatal("renewed lock was lost")
	}
	if err := coordination.ReleaseCompressionLock(ctx, rig.id, holder); err != nil {
		t.Fatal(err)
	}

	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("other TryCompressionLock failed: %v", err)
	}
	missing := &countingLocks{Coordination: coordination}
	lost := newSummaryLock(ctx, missing, rig.id, authority.LeaseHolder(rig.a.processKey(), rig.id+":lost"))
	lost.keep(0, 4)
	if missing.counted() != 4 {
		t.Errorf("lost-lock renewals = %d, want 4", missing.counted())
	}
	if lost.ctx.Err() != nil {
		t.Errorf("lost-lock refresher cancelled summary context: %v", context.Cause(lost.ctx))
	}
	if lockHolder(t, rig) != other {
		t.Error("lost-lock refresher overwrote other holder's lock")
	}
	lost.end(nil)
}

// TestKeepEndsTheSummaryOnAStoreFailure verifies that a store error cancels the summary context and propagates via failure and renew.
func TestKeepEndsTheSummaryOnAStoreFailure(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	replaced := &fault.StoreError{Kind: fault.ErrReplaced}
	failing := &countingLocks{Coordination: rig.store.Coordination(), fail: replaced}
	l := newSummaryLock(ctx, failing, rig.id, authority.LeaseHolder(rig.a.processKey(), rig.id+":replaced"))
	l.keep(time.Hour, 5)
	if failing.counted() != 1 {
		t.Errorf("renewals after store error = %d, want 1", failing.counted())
	}
	if !errors.Is(context.Cause(l.ctx), fault.ErrReplaced) {
		t.Fatalf("context cause = %v, want ErrReplaced", context.Cause(l.ctx))
	}
	if err := l.failure(ctx, context.Canceled); !errors.Is(err, fault.ErrReplaced) {
		t.Errorf("l.failure() = %v, want ErrReplaced", err)
	}
	if err := l.renew(ctx); !errors.Is(err, fault.ErrReplaced) {
		t.Errorf("l.renew() = %v, want ErrReplaced", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.failure(stopped, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("l.failure(cancelled) = %v, want context.Canceled", err)
	}
}

// TestRenewRefusesALostLock verifies that renew refreshes held locks and returns ErrCompressionBusy when the lock is lost (upstream
// publish_compression_child with require_lease_refresh and require_compression_lease,
// tests/persistence_sqlite/conversation_store/test_compression_lease_refresh_before_publish.py:33, :65, :114).
func TestRenewRefusesALostLock(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	l, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || l == nil {
		t.Fatalf("compressionOf failed: %v", err)
	}
	defer l.release()
	if err := l.renew(ctx); err != nil {
		t.Fatalf("renew(held) failed: %v", err)
	}
	coordination := rig.store.Coordination()
	if err := coordination.ReleaseCompressionLock(ctx, rig.id, l.holder); err != nil {
		t.Fatal(err)
	}
	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("other TryCompressionLock failed: %v", err)
	}
	if err := l.renew(ctx); !errors.Is(err, fault.ErrCompressionBusy) {
		t.Fatalf("renew(lost) = %v, want ErrCompressionBusy", err)
	}
	if lockHolder(t, rig) != other {
		t.Error("renew(lost) overwrote other holder's lock")
	}
}
