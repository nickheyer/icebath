package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// scriptedEngine is a test context engine that delegates Compress to a callback and records Settled outcomes.
type scriptedEngine struct {
	contexts.Engine
	due      bool
	compress func(ctx context.Context, request *contexts.Request) (*contexts.Result, error)
	mu       sync.Mutex
	settled  []contexts.Outcome
}

func (e *scriptedEngine) Due(context.Context, int) (bool, string) { return e.due, "" }
func (e *scriptedEngine) Announce(string, string) string          { return "" }
func (e *scriptedEngine) Compressed(string, string)               {}
func (e *scriptedEngine) Status() contexts.Status                 { return contexts.Status{} }
func (e *scriptedEngine) TimedOut(string, string, time.Duration)  {}

func (e *scriptedEngine) Compress(ctx context.Context, _ *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	return e.compress(ctx, request)
}

func (e *scriptedEngine) Settled(outcome contexts.Outcome) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settled = append(e.settled, outcome)
}

// outcomes returns the recorded Settled outcomes.
func (e *scriptedEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]contexts.Outcome(nil), e.settled...)
}

// lastAnswer is the final assistant reply stored by compressRig.
var lastAnswer = strings.Repeat("answer 2 ", 40)

// compressRig returns a test rig and run backed by a real store with three seeded exchanges.
func compressRig(t *testing.T) (*ledgerRig, *run) {
	t.Helper()
	rig := ledgered(t, false)
	r := rig.run(t)
	var list []*sessionsv1.Message
	for i := range 3 {
		list = append(list, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: strings.Repeat(fmt.Sprintf("question %d ", i), 40)},
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: strings.Repeat(fmt.Sprintf("answer %d ", i), 40)})
	}
	if err := rig.store.Append(t.Context(), rig.id, list...); err != nil {
		t.Fatal(err)
	}
	return rig, r
}

// summaryResult returns a summary result that preserves lastAnswer.
func summaryResult() *contexts.Result {
	return &contexts.Result{Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Summary of the talk so far."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: lastAnswer},
	}}
}

// orphanCompression marks the rig's session as ended for compression without creating a continuation.
func orphanCompression(t *testing.T, rig *ledgerRig) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(rig.cfg.Dir(), "sessions.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, float64(time.Now().Unix()),
		sessions.EndCompression, rig.id); err != nil {
		t.Fatal(err)
	}
}

// holdLock acquires the session compression lock under another process key until TTL expiry.
func holdLock(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := rig.store.Coordination().TryCompressionLock(t.Context(), rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("failed to acquire lock as another process: %v", err)
	}
	return other
}

// endReason returns the session's end reason, or empty if still active.
func endReason(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	session, err := rig.store.Get(t.Context(), rig.id)
	if err != nil {
		t.Fatal(err)
	}
	return session.GetEndReason()
}

// TestCompressReleasesItsLockOnEveryReturn verifies that compress always releases its lock on return and handles lock contention and orphaned sessions.
func TestCompressReleasesItsLockOnEveryReturn(t *testing.T) {
	beside := compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: time.Minute}
	failed := errors.New("summary model failed")
	for _, c := range []struct {
		name string
		// setup runs after seeding the transcript and returns the expected remaining lock holder, or empty if none.
		setup    func(t *testing.T, rig *ledgerRig, engine *scriptedEngine) string
		ask      compressing
		reason   string
		err      error
		stored   bool
		check    func(t *testing.T, rig *ledgerRig, r *run, engine *scriptedEngine)
		fillSlot bool
	}{
		{name: "pool saturated", ask: beside, reason: "saturated", fillSlot: true},
		{name: "another process summarizes", ask: beside, reason: "lock", setup: func(t *testing.T, rig *ledgerRig, _ *scriptedEngine) string {
			return holdLock(t, rig)
		}},
		{name: "orphan kept closed by live lock", ask: beside, reason: "lock",
			setup: func(t *testing.T, rig *ledgerRig, _ *scriptedEngine) string {
				orphanCompression(t, rig)
				return holdLock(t, rig)
			}, check: func(t *testing.T, rig *ledgerRig, _ *run, _ *scriptedEngine) {
				if reason := endReason(t, rig); reason != sessions.EndCompression {
					t.Errorf("orphan held by live lock has end reason %q", reason)
				}
			}},
		{name: "orphan reopened and summarized", ask: beside, stored: true,
			setup: func(t *testing.T, rig *ledgerRig, engine *scriptedEngine) string {
				orphanCompression(t, rig)
				engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return summaryResult(), nil }
				return ""
			}, check: func(t *testing.T, rig *ledgerRig, _ *run, _ *scriptedEngine) {
				if reason := endReason(t, rig); reason != "" {
					t.Errorf("orphan remained ended with reason %q", reason)
				}
			}},
		{name: "continued during side-channel compression", ask: beside, reason: "rotated", setup: continueSession},
		{name: "continued and adopted", ask: compressing{trigger: "manual", force: true, bypass: true}, reason: "rotated", stored: true,
			setup: continueSession, check: func(t *testing.T, rig *ledgerRig, r *run, _ *scriptedEngine) {
				if r.sessionID() == rig.id {
					t.Error("run stayed on the old session instead of adopting continuation")
				}
			}},
		{name: "not due", ask: compressing{trigger: "preflight"}, reason: "blocked"},
		{name: "engine failed", ask: beside, reason: "blocked", err: failed,
			setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
				engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return nil, failed }
				return ""
			}},
		{name: "timed out", ask: beside, reason: "timeout", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return nil, nil }
			return ""
		}},
		{name: "aborted", ask: beside, reason: "aborted", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Aborted: true}, nil
			}
			return ""
		}},
		{name: "unchanged", ask: beside, reason: "unchanged", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(_ context.Context, request *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: request.Messages}, nil
			}
			return ""
		}},
		{name: "empty", ask: beside, reason: "empty", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: []*sessionsv1.Message{}}, nil
			}
			return ""
		}},
		{name: "would grow", ask: beside, reason: "refused", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
				return &contexts.Result{Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: strings.Repeat("longer ", 5000)}}},
					nil
			}
			return ""
		}},
		{name: "lock lost before commit", ask: beside, reason: "failed", setup: lostLock,
			check: func(t *testing.T, _ *ledgerRig, _ *run, engine *scriptedEngine) {
				outcomes := engine.outcomes()
				if len(outcomes) == 0 || !strings.Contains(outcomes[len(outcomes)-1].Failure, "lost its lock") {
					t.Errorf("summary with lost lock settled %v, want failure containing 'lost its lock'", outcomes)
				}
			}},
		{name: "stored", ask: beside, stored: true, setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
			engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return summaryResult(), nil }
			return ""
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig, r := compressRig(t)
			engine := &scriptedEngine{compress: func(context.Context, *contexts.Request) (*contexts.Result, error) {
				t.Error("engine.Compress should not be called when compression is skipped")
				return nil, nil
			}}
			holder := ""
			if c.setup != nil {
				holder = c.setup(t, rig, engine)
			}
			if c.fillSlot {
				for range compressionSlots {
					rig.a.slots <- struct{}{}
				}
				defer func() {
					for range compressionSlots {
						<-rig.a.slots
					}
				}()
			}
			settings := rig.a.settings(r)
			out, err := rig.a.compress(t.Context(), r, settings, &contexts.Env{Session: r.sessionID(), Config: settings}, engine, c.ask)
			if !errors.Is(err, c.err) || (c.err == nil && err != nil) {
				t.Fatalf("compress returned err=%v, want %v", err, c.err)
			}
			if out.reason != c.reason || out.stored != c.stored {
				t.Errorf("compress returned reason=%q stored=%v, want reason=%q stored=%v", out.reason, out.stored, c.reason, c.stored)
			}
			if got := lockHolder(t, rig); got != holder {
				t.Errorf("remaining lock holder = %q, want %q", got, holder)
			}
			if c.check != nil {
				c.check(t, rig, r, engine)
			}
		})
	}
}

// continueSession creates a continuation session without holding the lock.
func continueSession(t *testing.T, rig *ledgerRig, _ *scriptedEngine) string {
	t.Helper()
	ctx := t.Context()
	_, _, revision, err := rig.store.TranscriptMark(ctx, rig.id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.store.Continue(ctx, rig.id, revision, &sessionsv1.Session{},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Summary carried on."}}); err != nil {
		t.Fatal(err)
	}
	return ""
}

// lostLock releases the lock and acquires it for another process while engine.Compress runs.
func lostLock(t *testing.T, rig *ledgerRig, engine *scriptedEngine) string {
	t.Helper()
	other := authority.LeaseHolder("another-process", "summary")
	engine.compress = func(ctx context.Context, _ *contexts.Request) (*contexts.Result, error) {
		coordination := rig.store.Coordination()
		mine, err := coordination.CompressionLockHolder(ctx, rig.id)
		if err != nil {
			return nil, err
		}
		if err := coordination.ReleaseCompressionLock(ctx, rig.id, mine); err != nil {
			return nil, err
		}
		if taken, err := coordination.TryCompressionLock(ctx, rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
			return nil, fmt.Errorf("failed to acquire lock as another process: %v", err)
		}
		return summaryResult(), nil
	}
	return other
}

// TestADeferredSummaryHearsTheHolderAndIsToldOnce verifies that lock-deferred compressions record the lock holder and notify automatic triggers once.
func TestADeferredSummaryHearsTheHolderAndIsToldOnce(t *testing.T) {
	rig, r := compressRig(t)
	other := holdLock(t, rig)
	engine := &scriptedEngine{due: true, compress: func(context.Context, *contexts.Request) (*contexts.Result, error) {
		t.Error("engine.Compress called while another compression held the lock")
		return nil, nil
	}}
	settings := rig.a.settings(r)
	env := &contexts.Env{Session: rig.id, Config: settings}
	told := func() int {
		r.mu.Lock()
		defer r.mu.Unlock()
		n := 0
		for _, notice := range r.notices {
			if strings.Contains(notice.text, "Another summary of this session is already running") {
				n++
			}
		}
		return n
	}
	for _, ask := range []compressing{{trigger: "preflight"}, {trigger: "pre_api"}, {trigger: "manual", force: true}, {trigger: "cleanup",
		beside: true, idle: time.Minute, ceiling: time.Minute}} {
		out, err := rig.a.compress(t.Context(), r, settings, env, engine, ask)
		if err != nil || out.reason != "lock" || out.stored {
			t.Fatalf("%s compression returned reason=%q (%v)", ask.trigger, out.reason, err)
		}
		r.mu.Lock()
		deferred := r.cx.deferred
		r.mu.Unlock()
		if deferred != "lock:"+other {
			t.Errorf("%s compression deferred=%q, want lock:%s", ask.trigger, deferred, other)
		}
	}
	if n := told(); n != 1 {
		t.Errorf("lock contention notice sent %d times, want 1", n)
	}
	if got := lockHolder(t, rig); got != other {
		t.Errorf("deferred compressions changed lock holder to %q, want %q", got, other)
	}
}

// TestTheContendedRecord verifies telemetry fields for a lock-contended compression attempt.
func TestTheContendedRecord(t *testing.T) {
	contended := func(session, holder string, ask compressing) map[string]any {
		return newAttempt(&contexts.Env{Session: session}, nil, ask, "icebath").record(attemptEnd{status: "aborted", split: "aborted",
			failure: "lock_contended", holder: holder}, 0)
	}
	record := contended("s1", "holder-a", compressing{trigger: "preflight"})
	for key, want := range map[string]any{"session_id": "s1", "holder": "holder-a", "trigger_source": "turn_start_threshold", "manual": false,
		"commit_status": "aborted", "split_status": "aborted", "failure_class": "lock_contended", "method": "none"} {
		if record[key] != want {
			t.Errorf("record[%s] = %v, want %v", key, record[key], want)
		}
	}
	if id, _ := record["attempt_id"].(string); len(id) != 32 || id == contended("s1", "", compressing{})["attempt_id"] {
		t.Errorf("unexpected attempt_id %q", id)
	}
	if manual := contended("s1", "", compressing{trigger: "manual", force: true}); manual["manual"] != true || manual["holder"] != nil {
		t.Errorf("manual contended record = %v", manual)
	}
}
