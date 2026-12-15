package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// on builds an AuxiliaryCall under the default profile.
func on(model, provider, base string) sessions.AuxiliaryCall {
	return sessions.AuxiliaryCall{Model: model, Provider: provider, BaseURL: base, Profile: "default"}
}

// Verifies that carried maps each usage row onto its own route and splits unpriced and included calls.
func TestCarriedTakesEveryRowOnItsRoute(t *testing.T) {
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "https://a.example",
		Usage: &sessionsv1.Usage{Input: 120, Output: 12, CacheRead: 5, ApiCalls: 4, EstimatedCost: 0.85, CostStatus: insights.Estimated,
			CostSource: "table"}}
	rows := []insights.Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Usage: insights.Usage{Calls: 3, Input: 100, Output: 10,
			CacheRead: 5, Cost: 0.5}},
		{Model: "model-v", Provider: "provider-v", Task: speechconfig.VoiceChat, Usage: insights.Usage{Calls: 1, Input: 20, Output: 2,
			Cost: 0.1}},
		{Model: "model-a", Provider: "provider-a", BaseURL: "https://a.example", Task: "subagent", Usage: insights.Usage{Cost: 0.25}},
		{Model: "model-h", Provider: "provider-h", BaseURL: "https://h.example", Task: "compression", Usage: insights.Usage{Calls: 4,
			Input: 40, Output: 4, Reasoning: 1, Cost: 0.04, Unpriced: 1, Included: 1}},
	}
	turns := on("model-a", "provider-a", "https://a.example")
	turns.Tokens, turns.Calls, turns.Estimated, turns.CostStatus = sessions.TokenCounts{Input: 100, Output: 10, CacheRead: 5}, 3, 0.5,
		insights.Estimated
	voice := on("model-v", "provider-v", "")
	voice.Tokens, voice.Calls, voice.Estimated, voice.CostStatus = sessions.TokenCounts{Input: 20, Output: 2}, 1, 0.1, insights.Estimated
	subagents := on("model-a", "provider-a", "https://a.example")
	subagents.Estimated = 0.25
	unknown := on("model-h", "provider-h", "https://h.example")
	unknown.Calls, unknown.CostStatus = 1, insights.Unpriced
	covered := on("model-h", "provider-h", "https://h.example")
	covered.Calls, covered.CostStatus = 1, insights.Included
	helper := on("model-h", "provider-h", "https://h.example")
	helper.Tokens, helper.Calls, helper.Estimated, helper.CostStatus = sessions.TokenCounts{Input: 40, Output: 4, Reasoning: 1}, 2, 0.04,
		insights.Estimated
	want := []sessions.AuxiliaryCall{turns, voice, subagents, unknown, covered, helper}
	if got := carried(session, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("carried() = %+v, want %+v", got, want)
	}
}

// Verifies that counter totals exceeding row sums are emitted on the session's model and route.
func TestCarriedTakesWhatTheCountersHoldBeyondTheRows(t *testing.T) {
	total, first := 0.3, 0.1
	session := &sessionsv1.Session{Model: "model-a", Provider: "provider-a", BaseUrl: "${A_URL}",
		Usage: &sessionsv1.Usage{Input: 50, Output: 5, ApiCalls: 2, EstimatedCost: total, CostStatus: insights.Unpriced, CostSource: "none"}}
	rows := []insights.Row{
		{Model: "model-a", Provider: "provider-a", BaseURL: "${A_URL}", Usage: insights.Usage{Calls: 1, Input: 20, Output: 2, Cost: first}},
		{Model: "unknown", Task: "vision", Usage: insights.Usage{Calls: 1, Input: 7, Output: 1, Unpriced: 1}},
	}
	turns := on("model-a", "provider-a", "${A_URL}")
	turns.Tokens, turns.Calls, turns.Estimated, turns.CostStatus = sessions.TokenCounts{Input: 20, Output: 2}, 1, first, insights.Estimated
	unknown := on("unknown", "", "")
	unknown.Calls, unknown.CostStatus = 1, insights.Unpriced
	tokens := on("unknown", "", "")
	tokens.Tokens = sessions.TokenCounts{Input: 7, Output: 1}
	rest := on("model-a", "provider-a", "${A_URL}")
	rest.Tokens, rest.Calls, rest.Estimated = sessions.TokenCounts{Input: 30, Output: 3}, 1, total-first
	rest.CostStatus, rest.CostSource = insights.Unpriced, "none"
	want := []sessions.AuxiliaryCall{turns, unknown, tokens, rest}
	if got := carried(session, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("carried() = %+v, want %+v", got, want)
	}
}

// Verifies that rows without calls preserve token status and empty reviews emit nothing.
func TestCarriedRowsWithoutCalls(t *testing.T) {
	rows := []insights.Row{
		{Model: "model-h", Task: "title", Usage: insights.Usage{Input: 5, Unpriced: 1}},
		{Model: "model-i", Task: "title", Usage: insights.Usage{Input: 6, Included: 1}},
		{Model: "model-j", Task: "title", Usage: insights.Usage{Input: 7}},
	}
	unknown, covered, plain := on("model-h", "", ""), on("model-i", "", ""), on("model-j", "", "")
	unknown.Tokens, unknown.CostStatus = sessions.TokenCounts{Input: 5}, insights.Unpriced
	covered.Tokens, covered.CostStatus = sessions.TokenCounts{Input: 6}, insights.Included
	plain.Tokens = sessions.TokenCounts{Input: 7}
	want := []sessions.AuxiliaryCall{unknown, covered, plain}
	if got := carried(&sessionsv1.Session{}, rows, "default"); !slices.Equal(got, want) {
		t.Errorf("carried() = %+v, want %+v", got, want)
	}
	if got := carried(&sessionsv1.Session{Model: "model-a"}, nil, "default"); got != nil {
		t.Errorf("empty review carried %+v, want nil", got)
	}
}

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
