package speech

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type trackedModel struct {
	id        string
	closed    atomic.Int32
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newTrackedModel(id string) *trackedModel {
	return &trackedModel{id: id, closedCh: make(chan struct{})}
}

func (m *trackedModel) Close() {
	m.closed.Add(1)
	m.closeOnce.Do(func() { close(m.closedCh) })
}

// waitForWaiters polls under cache.mu until key has an in-flight load with want blocked waiters.
func waitForWaiters[T Model](t *testing.T, cache *Resident[T], key string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cache.mu.Lock()
		flight := cache.loading[key]
		ready := len(cache.loading) == 1 && flight != nil && flight.waiters == want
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
			m, _, rel, err := cache.Acquire("model-a", func() (*trackedModel, error) {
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
	active, _, relActive, err := cache.Acquire("model-b", func() (*trackedModel, error) {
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
		m, _, rel, err := cache.Acquire("stale", func() (*trackedModel, error) {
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
			_, _, _, errs[idx] = cache.Acquire("broken", func() (*trackedModel, error) {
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
	m, cached, rel, err := cache.Acquire("broken", func() (*trackedModel, error) {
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
		_, _, _, _ = cache.Acquire("panicky", func() (*trackedModel, error) {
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
			_, _, _, waiterErrs[idx] = cache.Acquire("panicky", func() (*trackedModel, error) {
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

	m, cached, rel, err := cache.Acquire("panicky", func() (*trackedModel, error) {
		return newTrackedModel("after-panic"), nil
	})
	if err != nil || cached || m.id != "after-panic" {
		t.Fatalf("Acquire after panic = (%+v, %v, %v), want fresh model", m, cached, err)
	}
	rel()
}
