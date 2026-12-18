package speech

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type trackedModel struct {
	id        string
	alive     atomic.Bool
	closed    atomic.Int32
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newTrackedModel(id string) *trackedModel {
	m := &trackedModel{id: id, closedCh: make(chan struct{})}
	m.alive.Store(true)
	return m
}

func (m *trackedModel) Alive() bool { return m.alive.Load() }

func (m *trackedModel) Close() {
	m.alive.Store(false)
	m.closed.Add(1)
	m.closeOnce.Do(func() { close(m.closedCh) })
}

// waitForWaiters polls under cache.mu until key has an in-flight load with want blocked waiters.
func waitForWaiters[T Model](t *testing.T, cache *Resident[T], key string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cache.mu.Lock()
		flight := cache.loads.flying[key]
		ready := len(cache.loads.flying) == 1 && flight != nil && flight.waiters == want
		cache.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d waiters on %q", want, key)
}

func waitClosed(t *testing.T, m *trackedModel) {
	t.Helper()
	select {
	case <-m.closedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("model %q was never closed", m.id)
	}
}

// TestResidentRefCountsActiveLeasesAndCoalescesLoads verifies deterministic singleflight coalescing
// and deferred Close on Evict and Clear until active leases are released.
func TestResidentRefCountsActiveLeasesAndCoalescesLoads(t *testing.T) {
	var cache Resident[*trackedModel]
	var loads atomic.Int32
	entered := make(chan struct{})
	gate := make(chan struct{})

	var wg sync.WaitGroup
	results := make([]*trackedModel, 4)
	releases := make([]func(), 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			m, _, rel, err := cache.Acquire(context.Background(), "model-a", func(context.Context) (*trackedModel, error) {
				if loads.Add(1) == 1 {
					close(entered)
				}
				<-gate
				return newTrackedModel("model-a"), nil
			})
			if err != nil {
				t.Errorf("Acquire(%d) failed: %v", idx, err)
				return
			}
			results[idx], releases[idx] = m, rel
		}(i)
	}

	<-entered
	waitForWaiters(t, &cache, "model-a", 3)
	close(gate)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("coalesced Acquire called load %d times, want 1", got)
	}
	shared := results[0]
	for i, m := range results {
		if m != shared {
			t.Fatalf("caller %d received distinct model pointer", i)
		}
	}

	// Evicting while leases remain active must keep the model open until the final release.
	cache.Evict("model-a", shared)
	for i := range 3 {
		releases[i]()
	}
	select {
	case <-shared.closedCh:
		t.Fatal("model closed while one lease remained active")
	default:
	}
	releases[3]()
	waitClosed(t, shared)
	if got := shared.closed.Load(); got != 1 {
		t.Fatalf("model closed %d times after final release, want 1", got)
	}

	// Clear must also wait for active leases before invoking Close.
	active, _, relActive, err := cache.Acquire(context.Background(), "model-b", func(context.Context) (*trackedModel, error) {
		return newTrackedModel("model-b"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cleared := cache.Clear(); cleared != 1 {
		t.Fatalf("Clear() = %d, want 1", cleared)
	}
	select {
	case <-active.closedCh:
		t.Fatal("Clear() closed model while lease was still held")
	default:
	}
	relActive()
	waitClosed(t, active)
	if got := active.closed.Load(); got != 1 {
		t.Fatalf("active model closed %d times after release, want 1", got)
	}
}

// TestResidentClearDuringLoadDoesNotKeepModelCached verifies that a Clear issued while load is running
// prevents the finished model from entering the cache and closes it once the caller releases.
func TestResidentClearDuringLoadDoesNotKeepModelCached(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})

	type outcome struct {
		model   *trackedModel
		release func()
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		m, _, rel, err := cache.Acquire(context.Background(), "stale", func(context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			return newTrackedModel("stale"), nil
		})
		done <- outcome{model: m, release: rel, err: err}
	}()

	<-entered
	if cleared := cache.Clear(); cleared != 0 {
		t.Fatalf("Clear() = %d, want 0", cleared)
	}
	close(gate)

	res := <-done
	if res.err != nil {
		t.Fatalf("Acquire failed: %v", res.err)
	}
	// The stale model must not remain cached after Clear.
	if cleared := cache.Clear(); cleared != 0 {
		t.Fatalf("Clear() after stale load finished = %d, want 0", cleared)
	}
	select {
	case <-res.model.closedCh:
		t.Fatal("stale model closed before caller released its lease")
	default:
	}
	res.release()
	waitClosed(t, res.model)
}

// TestResidentErrorPropagatesToWaiters verifies that a load failure is returned to all coalesced waiters
// and leaves the key clean for subsequent loads.
func TestResidentErrorPropagatesToWaiters(t *testing.T) {
	var cache Resident[*trackedModel]
	sentinel := errors.New("load failed")
	entered := make(chan struct{})
	gate := make(chan struct{})

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _, errs[idx] = cache.Acquire(context.Background(), "broken", func(context.Context) (*trackedModel, error) {
				close(entered)
				<-gate
				return nil, sentinel
			})
		}(i)
	}

	<-entered
	waitForWaiters(t, &cache, "broken", 3)
	close(gate)
	wg.Wait()

	for i, err := range errs {
		if !errors.Is(err, sentinel) {
			t.Errorf("caller %d error = %v, want %v", i, err, sentinel)
		}
	}

	// A later Acquire must succeed rather than stay wedged on the failed flight.
	m, cached, rel, err := cache.Acquire(context.Background(), "broken", func(context.Context) (*trackedModel, error) {
		return newTrackedModel("recovered"), nil
	})
	if err != nil || cached || m.id != "recovered" {
		t.Fatalf("recovery Acquire = (%+v, %v, %v), want fresh recovered model", m, cached, err)
	}
	rel()
}

// TestResidentPanicUnblocksWaitersAndCleansUp verifies that a panic in load cleans up the flight,
// wakes blocked waiters with an error, and allows subsequent loads on the same key.
func TestResidentPanicUnblocksWaitersAndCleansUp(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})

	leaderPanicked := make(chan any, 1)
	go func() {
		defer func() { leaderPanicked <- recover() }()
		_, _, _, _ = cache.Acquire(context.Background(), "panicky", func(context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			panic("boom")
		})
	}()

	<-entered
	var wg sync.WaitGroup
	waiterErrs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _, waiterErrs[idx] = cache.Acquire(context.Background(), "panicky", func(context.Context) (*trackedModel, error) {
				t.Error("waiter unexpectedly ran loader")
				return nil, nil
			})
		}(i)
	}

	waitForWaiters(t, &cache, "panicky", 2)
	close(gate)

	if recovered := <-leaderPanicked; recovered != "boom" {
		t.Fatalf("leader recovered = %v, want boom", recovered)
	}
	wg.Wait()
	for i, err := range waiterErrs {
		if err == nil {
			t.Errorf("waiter %d error = nil, want non-nil after leader panic", i)
		}
	}

	m, cached, rel, err := cache.Acquire(context.Background(), "panicky", func(context.Context) (*trackedModel, error) {
		return newTrackedModel("after-panic"), nil
	})
	if err != nil || cached || m.id != "after-panic" {
		t.Fatalf("Acquire after panic = (%+v, %v, %v), want fresh model", m, cached, err)
	}
	rel()
}

// TestResidentSoleCallerCancellationCancelsLoader verifies that canceling the sole caller unblocks Acquire
// immediately and cancels the loader context so abandoned downloads or stuck workers stop promptly.
func TestResidentSoleCallerCancellationCancelsLoader(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	loadCanceled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(ctx, "sole", func(loadCtx context.Context) (*trackedModel, error) {
			close(entered)
			<-loadCtx.Done()
			close(loadCanceled)
			return nil, loadCtx.Err()
		})
		done <- err
	}()

	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("sole Acquire err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sole Acquire did not unblock on cancellation")
	}
	select {
	case <-loadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("loader context was not canceled after sole caller canceled")
	}
}

// TestResidentKeepsAModelLoadedAfterEveryCallerLeft verifies that a load which still ends well once its only caller left
// is cached for the next caller instead of being closed and loaded again.
func TestResidentKeepsAModelLoadedAfterEveryCallerLeft(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(ctx, "kept", func(context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			return newTrackedModel("kept"), nil
		})
		done <- err
	}()

	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("sole Acquire err = %v, want context.Canceled", err)
	}
	close(gate)

	m, cached, rel, err := cache.Acquire(context.Background(), "kept", func(context.Context) (*trackedModel, error) {
		t.Error("a model that finished loading was loaded again")
		return newTrackedModel("again"), nil
	})
	if err != nil || !cached || m.id != "kept" || m.closed.Load() != 0 {
		t.Fatalf("Acquire after an abandoned load ended well = (%+v, cached=%v, %v), want the kept model open and cached", m, cached, err)
	}
	rel()
}

// TestResidentRetriesALoadCanceledBeforeACallerJoined verifies that a caller joining a load every earlier caller left
// is not failed by whatever error the canceled loader ends with, and loads again.
func TestResidentRetriesALoadCanceledBeforeACallerJoined(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	load := func(loadCtx context.Context) (*trackedModel, error) {
		if calls.Add(1) > 1 {
			return newTrackedModel("again"), nil
		}
		close(entered)
		<-loadCtx.Done()
		<-gate
		return nil, errors.New("worker killed")
	}

	first := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(ctx, "left", load)
		first <- err
	}()
	<-entered
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("sole Acquire err = %v, want context.Canceled", err)
	}

	type res struct {
		m   *trackedModel
		rel func()
		err error
	}
	joined := make(chan res, 1)
	go func() {
		m, _, rel, err := cache.Acquire(context.Background(), "left", load)
		joined <- res{m: m, rel: rel, err: err}
	}()
	waitForWaiters(t, &cache, "left", 1)
	close(gate)

	got := <-joined
	if got.err != nil || got.m == nil || got.m.id != "again" || calls.Load() != 2 {
		t.Fatalf("caller that joined an abandoned load = (%+v, %v) after %d loads, want a second load", got.m, got.err, calls.Load())
	}
	got.rel()
}

// TestResidentSettlesALoaderThatNeverReturns verifies that a loader which panics after its caller left, or ends its goroutine
// without returning, fails the load for whoever waits on it and leaves the key free for the next load.
func TestResidentSettlesALoaderThatNeverReturns(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())

	left := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(ctx, "panicky", func(context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			panic("boom")
		})
		left <- err
	}()
	<-entered
	cancel()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Fatalf("sole Acquire err = %v, want context.Canceled", err)
	}

	joined := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(context.Background(), "panicky", func(context.Context) (*trackedModel, error) {
			t.Error("waiter unexpectedly ran loader")
			return nil, nil
		})
		joined <- err
	}()
	waitForWaiters(t, &cache, "panicky", 1)
	close(gate)
	if err := <-joined; err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("waiter on a loader that panicked after its caller left got %v, want the loader's failure", err)
	}

	if _, _, _, err := cache.Acquire(context.Background(), "exits", func(context.Context) (*trackedModel, error) {
		runtime.Goexit()
		return nil, nil
	}); err == nil {
		t.Fatal("Acquire returned no error for a loader that ended its goroutine")
	}

	for _, key := range []string{"panicky", "exits"} {
		m, cached, rel, err := cache.Acquire(context.Background(), key, func(context.Context) (*trackedModel, error) {
			return newTrackedModel("after"), nil
		})
		if err != nil || cached || m.id != "after" {
			t.Fatalf("Acquire(%q) after a loader that never returned = (%+v, %v, %v), want fresh model", key, m, cached, err)
		}
		rel()
	}
}

// TestResidentWaiterCancellation verifies that canceling a waiter's context unblocks it immediately
// while the leader finishes loading normally.
func TestResidentWaiterCancellation(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})

	leaderDone := make(chan error, 1)
	go func() {
		m, _, rel, err := cache.Acquire(context.Background(), "slow", func(context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			return newTrackedModel("slow"), nil
		})
		if err == nil && m != nil {
			rel()
		}
		leaderDone <- err
	}()

	<-entered
	waiterCtx, cancel := context.WithCancel(context.Background())
	waiterErr := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(waiterCtx, "slow", func(context.Context) (*trackedModel, error) {
			t.Error("canceled waiter unexpectedly ran loader")
			return nil, nil
		})
		waiterErr <- err
	}()

	waitForWaiters(t, &cache, "slow", 1)
	cancel()
	select {
	case err := <-waiterErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not unblock after context cancellation")
	}

	close(gate)
	if err := <-leaderDone; err != nil {
		t.Fatalf("leader failed after waiter canceled: %v", err)
	}
}

// TestResidentLeaderCancellationDoesNotPropagateToWaiters verifies that canceling the leader's context
// leaves the loader context live for waiters, and that a live waiter retries if a flight ends with a context error.
func TestResidentLeaderCancellationDoesNotPropagateToWaiters(t *testing.T) {
	var cache Resident[*trackedModel]
	entered := make(chan struct{})
	gate := make(chan struct{})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())

	type res struct {
		m   *trackedModel
		rel func()
		err error
	}
	leaderRes := make(chan res, 1)
	go func() {
		m, _, rel, err := cache.Acquire(leaderCtx, "shared", func(loadCtx context.Context) (*trackedModel, error) {
			close(entered)
			<-gate
			if err := loadCtx.Err(); err != nil {
				return nil, err
			}
			return newTrackedModel("shared"), nil
		})
		leaderRes <- res{m: m, rel: rel, err: err}
	}()

	<-entered
	waiterRes := make(chan res, 1)
	go func() {
		m, _, rel, err := cache.Acquire(context.Background(), "shared", func(context.Context) (*trackedModel, error) {
			t.Error("waiter unexpectedly ran loader")
			return nil, nil
		})
		waiterRes <- res{m: m, rel: rel, err: err}
	}()

	waitForWaiters(t, &cache, "shared", 1)
	cancelLeader()
	close(gate)

	gotWaiter := <-waiterRes
	if gotWaiter.err != nil || gotWaiter.m == nil || gotWaiter.m.id != "shared" {
		t.Fatalf("waiter = (%+v, %v), want shared model without error", gotWaiter.m, gotWaiter.err)
	}
	gotWaiter.rel()

	gotLeader := <-leaderRes
	if !errors.Is(gotLeader.err, context.Canceled) {
		t.Fatalf("canceled leader err = %v, want context.Canceled", gotLeader.err)
	}

	// If a leader's loader itself returns a context error, a live waiter retries and succeeds.
	var calls atomic.Int32
	entered2 := make(chan struct{})
	gate2 := make(chan struct{})
	errLeader := make(chan error, 1)
	go func() {
		_, _, _, err := cache.Acquire(context.Background(), "retry", func(context.Context) (*trackedModel, error) {
			if calls.Add(1) == 1 {
				close(entered2)
				<-gate2
				return nil, context.DeadlineExceeded
			}
			return newTrackedModel("retried"), nil
		})
		errLeader <- err
	}()
	<-entered2
	retried := make(chan res, 1)
	go func() {
		m, _, rel, err := cache.Acquire(context.Background(), "retry", func(context.Context) (*trackedModel, error) {
			calls.Add(1)
			return newTrackedModel("retried"), nil
		})
		retried <- res{m: m, rel: rel, err: err}
	}()
	waitForWaiters(t, &cache, "retry", 1)
	close(gate2)
	if err := <-errLeader; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("leader err = %v, want context.DeadlineExceeded", err)
	}
	gotRetry := <-retried
	if gotRetry.err != nil || gotRetry.m == nil || gotRetry.m.id != "retried" {
		t.Fatalf("retried waiter = (%+v, %v), want retried model", gotRetry.m, gotRetry.err)
	}
	gotRetry.rel()
}

// TestResidentEvictsDeadModelOnAcquire verifies that a cached model reporting Alive() == false
// is evicted, closed, and replaced transparently on the next Acquire.
func TestResidentEvictsDeadModelOnAcquire(t *testing.T) {
	var cache Resident[*trackedModel]
	first, cached, rel1, err := cache.Acquire(context.Background(), "worker", func(context.Context) (*trackedModel, error) {
		return newTrackedModel("first"), nil
	})
	if err != nil || cached {
		t.Fatalf("first Acquire = (%v, %v, %v), want fresh model", first, cached, err)
	}
	rel1()

	first.alive.Store(false)
	second, cached, rel2, err := cache.Acquire(context.Background(), "worker", func(context.Context) (*trackedModel, error) {
		return newTrackedModel("second"), nil
	})
	if err != nil || cached || second == first || second.id != "second" {
		t.Fatalf("Acquire after dead model = (%+v, cached=%v, err=%v), want fresh second model", second, cached, err)
	}
	waitClosed(t, first)
	rel2()
}
