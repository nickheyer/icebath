package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// countingLocks is the coordination of a real store whose renewals of compression locks are counted. A renewal fails with fail while it is
// set, and landed hears of each renewal that answered true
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

// counted returns how many renewals were asked for
func (c *countingLocks) counted() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewals
}

// lockHolder returns the holder of the compression lock of the rig's session in the store, empty for none
func lockHolder(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	holder, err := rig.store.Coordination().CompressionLockHolder(t.Context(), rig.id)
	if err != nil {
		t.Fatal(err)
	}
	return holder
}

// A summary takes the compression lock of its session in the store under a holder that names this process, the session and the summary,
// so the store judges the holder by this process and a release names this summary alone (upstream _compression_lock_holder,
// agent/conversation_compression.py:1637; tests/persistence_sqlite/coordination/test_compression_locks.py:84 and :151, a holder that
// names a process is judged by it, any other waits for its expiry)
func TestCompressionLockNamesThisProcessAndTheSummary(t *testing.T) {
	rig := ledgered(t, false)
	l, other, err := rig.a.compressionOf(t.Context(), rig.store, rig.id)
	if err != nil || l == nil || other != "" {
		t.Fatalf("the take gave the lock %v with the other holder %q (%v)", l, other, err)
	}
	key, named := authority.HolderProcess(l.holder)
	if !named || key == "" || key != rig.a.processKey() {
		t.Errorf("the holder %q names the process %q (%v), not this one, %q", l.holder, key, named, rig.a.processKey())
	}
	if !strings.HasPrefix(l.holder, rig.a.processKey()+":"+rig.id+":") || len(l.holder) <= len(rig.a.processKey()+":"+rig.id+":") {
		t.Errorf("the holder %q does not name the session and the summary", l.holder)
	}
	if holder := lockHolder(t, rig); holder != l.holder {
		t.Errorf("the store has the lock under %q", holder)
	}
	l.release()
	if holder := lockHolder(t, rig); holder != "" {
		t.Errorf("the released lock is still held by %q", holder)
	}
}

// A second summary of a session in this process is deferred while the first holds the lock, and learns who holds it; once the first let go,
// the next summary takes the lock (upstream test_concurrent_compression_does_not_fork_session,
// tests/agent/test_compression_concurrent_fork.py:589, and test_idle_compaction_defers_to_held_compression_lock,
// tests/agent/test_idle_compaction_lock_and_guards.py:119)
func TestASecondSummaryOfTheSessionIsDeferred(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	first, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || first == nil {
		t.Fatalf("the first summary got no lock (%v)", err)
	}
	second, other, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || second != nil {
		t.Fatalf("a second summary of the session took the lock %v (%v)", second, err)
	}
	if other != first.holder {
		t.Errorf("the deferred summary was told the holder %q, not %q", other, first.holder)
	}
	first.release()
	third, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || third == nil {
		t.Fatalf("a summary after the first let go got no lock (%v)", err)
	}
	third.release()
}

// The release of a summary deletes the lock only while it names that summary: a summary that lost its lock never deletes the lock that the
// next one took (upstream release_holder_only, agent/conversation_compression.py:2470-2487, and
// tests/persistence_sqlite/coordination/test_compression_locks.py:41; the external holder of
// test_idle_compaction_defers_to_held_compression_lock, tests/agent/test_idle_compaction_lock_and_guards.py:119, keeps its lock)
func TestReleaseLeavesALockTheSummaryDoesNotHold(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	first, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || first == nil {
		t.Fatalf("the first summary got no lock (%v)", err)
	}
	// The first summary's lock is gone, the way an expired lock is reclaimed, and the next summary takes the session
	if err := rig.store.Coordination().ReleaseCompressionLock(ctx, rig.id, first.holder); err != nil {
		t.Fatal(err)
	}
	second, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || second == nil {
		t.Fatalf("the next summary got no lock (%v)", err)
	}
	first.release()
	if holder := lockHolder(t, rig); holder != second.holder {
		t.Errorf("the release of the first summary left the lock with %q, not with the next summary %q", holder, second.holder)
	}
	second.release()
}

// The lock is let go after the summary's context ended, so a summary that was stopped never keeps the session from the next one until the
// lock expires (upstream test_fence_cancelled_compression_leaves_lock_reacquirable, tests/agent/test_compression_concurrent_fork.py:718)
func TestReleaseRunsAfterTheContextEnded(t *testing.T) {
	rig := ledgered(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	l, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || l == nil {
		t.Fatalf("the summary got no lock (%v)", err)
	}
	cancel()
	l.release()
	if holder := lockHolder(t, rig); holder != "" {
		t.Fatalf("a summary stopped before its release left the lock with %q", holder)
	}
	next, _, err := rig.a.compressionOf(t.Context(), rig.store, rig.id)
	if err != nil || next == nil {
		t.Fatalf("the next summary got no lock (%v)", err)
	}
	next.release()
}

// The refresher renews at half the lifetime, between a second and a minute, and gives up after as many misses in a row as fit in one
// lifetime, so a lock whose renewals keep failing is never kept past its lifetime (upstream
// test_lease_refresher_failure_window_is_bounded_by_ttl, tests/agent/test_compression_concurrent_fork.py:1530)
func TestLockRenewalStaysWithinOneLifetime(t *testing.T) {
	for _, ttl := range []time.Duration{authority.CompressionLockTTL, 10 * time.Second, time.Second, 500 * time.Millisecond, 2 * time.Hour} {
		every, most := lockRenewal(ttl)
		if every < time.Second || every > time.Minute || (every != ttl/2 && every != time.Second && every != time.Minute) {
			t.Errorf("a lock of %s is renewed every %s", ttl, every)
		}
		if most != max(1, int(ttl/every)) || most < 1 {
			t.Errorf("a lock of %s gives up after %d misses, renewed every %s", ttl, most, every)
		}
		if most > 1 && time.Duration(most)*every > ttl {
			t.Errorf("a lock of %s is kept %s without a renewal that landed", ttl, time.Duration(most)*every)
		}
	}
	if every, most := lockRenewal(authority.CompressionLockTTL); every != time.Minute || most != 5 {
		t.Errorf("the compression lock is renewed every %s and given up after %d misses", every, most)
	}
}

// The refresher renews a held lock again and again while the summary runs, and gives up without ending the summary after the miss limit
// when the lock is another holder's, the way upstream's refresher stops while the attempt goes on and its publication then finds the lease
// lost (upstream _CompressionLockLeaseRefresher._run, agent/conversation_compression.py:1826-1850)
func TestKeepRenewsAndStopsAfterTheMissLimit(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	coordination := rig.store.Coordination()
	holder := authority.LeaseHolder(rig.a.processKey(), rig.id+":renewed")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, holder, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("the lock was not taken (%v)", err)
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
		t.Fatal("the renewed lock was lost")
	}
	if err := coordination.ReleaseCompressionLock(ctx, rig.id, holder); err != nil {
		t.Fatal(err)
	}

	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("the other holder took no lock (%v)", err)
	}
	missing := &countingLocks{Coordination: coordination}
	lost := newSummaryLock(ctx, missing, rig.id, authority.LeaseHolder(rig.a.processKey(), rig.id+":lost"))
	lost.keep(0, 4)
	if missing.counted() != 4 {
		t.Errorf("the refresher of a lost lock renewed %d times before it stopped, not 4", missing.counted())
	}
	if lost.ctx.Err() != nil {
		t.Errorf("the refresher of a lost lock ended the summary (%v)", context.Cause(lost.ctx))
	}
	if lockHolder(t, rig) != other {
		t.Error("the refresher of a lost lock took the other holder's lock")
	}
	lost.end(nil)
}

// A renewal that fails with an error, the store's file replaced, ends the summary through its context, and the summary returns that
// failure of the store whatever error the stopped work gave
func TestKeepEndsTheSummaryOnAStoreFailure(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	replaced := &fault.StoreError{Kind: fault.ErrReplaced}
	failing := &countingLocks{Coordination: rig.store.Coordination(), fail: replaced}
	l := newSummaryLock(ctx, failing, rig.id, authority.LeaseHolder(rig.a.processKey(), rig.id+":replaced"))
	l.keep(time.Hour, 5)
	if failing.counted() != 1 {
		t.Errorf("the refresher renewed %d times after the store failed", failing.counted())
	}
	if !errors.Is(context.Cause(l.ctx), fault.ErrReplaced) {
		t.Fatalf("the summary's context ended with %v", context.Cause(l.ctx))
	}
	if err := l.failure(ctx, context.Canceled); !errors.Is(err, fault.ErrReplaced) {
		t.Errorf("the summary returns %v", err)
	}
	if err := l.renew(ctx); !errors.Is(err, fault.ErrReplaced) {
		t.Errorf("the renewal before the store returns %v", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.failure(stopped, context.Canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("a summary whose own context ended returns %v", err)
	}
}

// The renewal right before the summary is stored keeps a held lock for its lifetime, and refuses with fault.ErrCompressionBusy a lock
// that another summary took meanwhile (upstream publish_compression_child with require_lease_refresh and require_compression_lease,
// tests/persistence_sqlite/conversation_store/test_compression_lease_refresh_before_publish.py:33, :65 and :114)
func TestRenewRefusesALostLock(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	l, _, err := rig.a.compressionOf(ctx, rig.store, rig.id)
	if err != nil || l == nil {
		t.Fatalf("the summary got no lock (%v)", err)
	}
	defer l.release()
	if err := l.renew(ctx); err != nil {
		t.Fatalf("the renewal of a held lock failed (%v)", err)
	}
	coordination := rig.store.Coordination()
	if err := coordination.ReleaseCompressionLock(ctx, rig.id, l.holder); err != nil {
		t.Fatal(err)
	}
	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := coordination.TryCompressionLock(ctx, rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("the other holder took no lock (%v)", err)
	}
	if err := l.renew(ctx); !errors.Is(err, fault.ErrCompressionBusy) {
		t.Fatalf("the renewal of a lost lock returned %v", err)
	}
	if lockHolder(t, rig) != other {
		t.Error("the renewal of a lost lock took the other holder's lock")
	}
}
