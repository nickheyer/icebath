package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/skills/pending"
)

// Verifies that review scopes set attended and review context flags properly.
func TestAReviewRunsAsAttendedAsTheUserAskedForIt(t *testing.T) {
	for _, attended := range []bool{true, false} {
		held := &review{Review: Review{Session: "s1", Attended: attended}, profile: "default"}
		ctx := held.scoped(context.Background())
		if !skills.Reviewing(ctx) || skills.Origin(ctx) != pending.Review {
			t.Errorf("attended=%t: reviewing=%t, origin=%q", attended, skills.Reviewing(ctx), skills.Origin(ctx))
		}
		if skills.Unattended(ctx) == attended {
			t.Errorf("attended=%t: unattended=%t", attended, skills.Unattended(ctx))
		}
	}
	if skills.Reviewing(context.Background()) || skills.Unattended(context.Background()) {
		t.Error("plain context should not be marked as a review")
	}
}

type fakeReviewDriver struct {
	started chan string
	ended   chan runner.Record
	mu      sync.Mutex
	records []runner.Record
}

func (*fakeReviewDriver) Sources() []runner.Source { return nil }

func (d *fakeReviewDriver) Drive(ctx context.Context, run *runner.Run) (runner.Reply, error) {
	d.started <- run.Origin
	<-ctx.Done()
	return runner.Reply{Stopped: true}, ctx.Err()
}

func (*fakeReviewDriver) Note(context.Context, string, string) error { return nil }
func (*fakeReviewDriver) Idle(string) bool                           { return true }

func (d *fakeReviewDriver) Ended(record runner.Record) {
	d.mu.Lock()
	d.records = append(d.records, record)
	d.mu.Unlock()
	select {
	case d.ended <- record:
	default:
	}
}

func (*fakeReviewDriver) Delivered(string, runner.Sending) {}

func (d *fakeReviewDriver) endedRecords() []runner.Record {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.records)
}

func reviewHost(t *testing.T) (*Reviews, *runner.Runner, *fakeReviewDriver) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	drv := &fakeReviewDriver{
		started: make(chan string, 8),
		ended:   make(chan runner.Record, 8),
	}
	host.Register(drv)
	reviews := Register(&host.Registry, nil, stores, nil, nil)
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	return reviews, host, drv
}

func dispatchFakeReview(t *testing.T, host *runner.Runner, drv *fakeReviewDriver, origin string) *runner.Run {
	t.Helper()
	run, err := host.Dispatch(t.Context(), runner.Request{
		Profile: "default",
		Source:  Source,
		Origin:  origin,
		Text:    "review session",
	}, nil)
	if err != nil {
		t.Fatalf("Dispatch(%q) error = %v", origin, err)
	}
	select {
	case <-drv.started:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for driver to start %q", origin)
	}
	return run
}

func TestReleaseKeepsRunningReviewAndDropsSessionCounters(t *testing.T) {
	reviews, host, drv := reviewHost(t)
	run := dispatchFakeReview(t, host, drv, "s1")
	reviewCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reviews.mu.Lock()
	reviews.running["s1"] = &review{
		Review:  Review{Session: "s1"},
		profile: "default",
		origin:  "s1",
		run:     run,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	reviews.counts["s1"] = &count{turns: 4}
	reviews.decided["s1"] = verdict{memory: true}
	reviews.mu.Unlock()

	reviews.release(t.Context(), "s1")

	if reviewCtx.Err() != nil {
		t.Fatalf("release() cancelled running review context: %v", reviewCtx.Err())
	}
	if got := drv.endedRecords(); len(got) != 0 {
		t.Fatalf("release() stopped review run unexpectedly: %+v", got)
	}
	reviews.mu.Lock()
	_, hasCount := reviews.counts["s1"]
	_, hasDecided := reviews.decided["s1"]
	reviews.mu.Unlock()
	if hasCount || hasDecided {
		t.Fatalf("release() kept session state: count=%v decided=%v", hasCount, hasDecided)
	}
}

func TestDeletedStopsRunningAndQueuedReviews(t *testing.T) {
	t.Run("running review cancels context and calls CancelOf once with deleted reason", func(t *testing.T) {
		reviews, host, drv := reviewHost(t)
		run := dispatchFakeReview(t, host, drv, "s1")
		reviewCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		reviews.mu.Lock()
		reviews.running["s1"] = &review{
			Review:  Review{Session: "s1"},
			profile: "default",
			origin:  "s1",
			run:     run,
			cancel:  cancel,
			done:    make(chan struct{}),
		}
		reviews.mu.Unlock()

		reviews.Deleted([]string{"s1"})

		if reviewCtx.Err() == nil {
			t.Fatal("Deleted() did not cancel running review context")
		}
		select {
		case rec := <-drv.ended:
			want := "The reviewed session was deleted, so the review was stopped."
			if !rec.Reply.Stopped || rec.Reply.Failure != want {
				t.Fatalf("ended record = %+v, want Stopped=true Failure=%q", rec.Reply, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for CancelOf to stop running review")
		}
		if got := drv.endedRecords(); len(got) != 1 {
			t.Fatalf("ended count = %d, want 1", len(got))
		}
	})

	t.Run("queued review without run cancels context without calling CancelOf", func(t *testing.T) {
		reviews, host, drv := reviewHost(t)
		_ = dispatchFakeReview(t, host, drv, "s-other")
		queuedCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		reviews.mu.Lock()
		reviews.running["s-queued"] = &review{
			Review:  Review{Session: "s-queued"},
			profile: "default",
			origin:  "s-other",
			run:     nil,
			cancel:  cancel,
			done:    make(chan struct{}),
		}
		reviews.mu.Unlock()

		reviews.Deleted([]string{"s-queued"})

		if queuedCtx.Err() == nil {
			t.Fatal("Deleted() did not cancel queued review context")
		}
		if got := drv.endedRecords(); len(got) != 0 {
			t.Fatalf("queued review unexpectedly called CancelOf: %+v", got)
		}
	})
}

func TestDeletedStopsCompactedSessionReviewOnce(t *testing.T) {
	reviews, host, drv := reviewHost(t)
	run := dispatchFakeReview(t, host, drv, "old")
	reviewCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reviews.mu.Lock()
	reviews.running["old"] = &review{
		Review:  Review{Session: "old"},
		profile: "default",
		origin:  "old",
		run:     run,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	reviews.mu.Unlock()

	reviews.Continued("old", "new")
	reviews.Deleted([]string{"old"})

	if reviewCtx.Err() == nil {
		t.Fatal("Deleted(old) did not cancel compacted review")
	}
	select {
	case rec := <-drv.ended:
		if !rec.Reply.Stopped {
			t.Fatalf("expected stopped record, got %+v", rec.Reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compacted review cancellation")
	}
	if got := drv.endedRecords(); len(got) != 1 {
		t.Fatalf("ended count = %d, want 1", len(got))
	}
}

func TestDeletedIgnoresSessionWithoutReview(t *testing.T) {
	reviews, _, drv := reviewHost(t)
	reviews.Deleted([]string{"no-such-session"})
	if got := drv.endedRecords(); len(got) != 0 {
		t.Fatalf("unexpected cancellations = %+v", got)
	}
}

type quietReviewDriver struct {
	*fakeReviewDriver
	quietMu sync.Mutex
	gates   map[string]chan struct{}
	waited  chan string
}

func (d *quietReviewDriver) Quiet(session string) <-chan struct{} {
	d.quietMu.Lock()
	ch := d.gates[session]
	if ch == nil {
		ch = make(chan struct{})
		close(ch)
	}
	d.quietMu.Unlock()
	d.waited <- session
	return ch
}

func TestCompactionDuringQuietWaitsForTip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(taskKey(memoryconfig.ReviewDeferAge), "10m"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(taskKey(memoryconfig.ReviewEnabled), false); err != nil {
		t.Fatal(err)
	}
	oldGate, tipGate := make(chan struct{}), make(chan struct{})
	stores := &sessions.Registry{}
	host := runner.New(cfg, nil, stores, nil)
	drv := &quietReviewDriver{
		fakeReviewDriver: &fakeReviewDriver{started: make(chan string, 8), ended: make(chan runner.Record, 8)},
		gates:            map[string]chan struct{}{"old": oldGate, "tip": tipGate},
		waited:           make(chan string, 8),
	}
	host.Register(drv)
	reviews := Register(&host.Registry, nil, stores, nil, nil)
	t.Cleanup(func() {
		select {
		case <-oldGate:
		default:
			close(oldGate)
		}
		select {
		case <-tipGate:
		default:
			close(tipGate)
		}
		_ = host.Close()
		cfg.Close()
	})

	started, err := reviews.Start(cfg, "old", Memory, "", false)
	if err != nil || !started {
		t.Fatalf("Start(old) = (%v, %v), want (true, nil)", started, err)
	}
	select {
	case got := <-drv.waited:
		if got != "old" {
			t.Fatalf("first quiet wait = %q, want old", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for quiet(old)")
	}

	reviews.mu.Lock()
	held := reviews.running["old"]
	reviews.mu.Unlock()
	if held == nil {
		t.Fatal("missing running review for old")
	}

	reviews.Continued("old", "tip")
	close(oldGate)

	select {
	case got := <-drv.waited:
		if got != "tip" {
			t.Fatalf("second quiet wait = %q, want tip", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for quiet(tip) after compaction")
	}
	select {
	case <-held.done:
		t.Fatal("review finished before tip became idle")
	default:
	}

	close(tipGate)
	select {
	case <-held.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for compacted review to exit after tip became idle")
	}
}

func TestCompactionCancelsMovedReviewWhenTipAlreadyHasReview(t *testing.T) {
	reviews, host, drv := reviewHost(t)
	oldRun := dispatchFakeReview(t, host, drv, "old")
	tipRun := dispatchFakeReview(t, host, drv, "tip")
	oldCtx, oldCancel := context.WithCancel(context.Background())
	tipCtx, tipCancel := context.WithCancel(context.Background())
	defer oldCancel()
	defer tipCancel()

	tipHeld := &review{
		Review:  Review{Session: "tip"},
		profile: "default",
		origin:  "tip",
		run:     tipRun,
		cancel:  tipCancel,
		done:    make(chan struct{}),
	}
	reviews.mu.Lock()
	reviews.running["old"] = &review{
		Review:  Review{Session: "old"},
		profile: "default",
		origin:  "old",
		run:     oldRun,
		cancel:  oldCancel,
		done:    make(chan struct{}),
	}
	reviews.running["tip"] = tipHeld
	reviews.mu.Unlock()

	reviews.Continued("old", "tip")

	if oldCtx.Err() == nil {
		t.Fatal("Continued() did not cancel displaced review context")
	}
	if tipCtx.Err() != nil {
		t.Fatalf("Continued() canceled existing tip review: %v", tipCtx.Err())
	}
	select {
	case rec := <-drv.ended:
		if !rec.Reply.Stopped {
			t.Fatalf("expected displaced run to stop, got %+v", rec.Reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for displaced review run to stop")
	}
	reviews.mu.Lock()
	_, hasOld := reviews.running["old"]
	gotTip := reviews.running["tip"]
	reviews.mu.Unlock()
	if hasOld {
		t.Fatal("Continued() left old session in running map")
	}
	if gotTip != tipHeld {
		t.Fatal("Continued() overwrote tip's existing review")
	}
}
