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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// scriptedEngine is a context engine whose compression answers what compress gives it, and which keeps how each compression was settled.
// Due answers due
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

// outcomes returns how each compression was settled
func (e *scriptedEngine) outcomes() []contexts.Outcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]contexts.Outcome(nil), e.settled...)
}

// lastAnswer is the text of the newest reply of the transcript compressRig stores
var lastAnswer = strings.Repeat("answer 2 ", 40)

// compressRig returns the agent rig over a real store with its session taken by this process and three exchanges stored in it, and the run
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

// summaryResult is a summary that keeps the newest reply, which the compaction stores in place of the transcript
func summaryResult() *contexts.Result {
	return &contexts.Result{Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Summary of the talk so far."},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: lastAnswer},
	}}
}

// orphanCompression ends the rig's session for compression in the store file itself, with no continuation after it, the way a session imported
// without its lineage is left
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

// holdLock has another process hold the compression lock of the rig's session, and returns its holder, which names no process the store
// can ask about, so it lasts until it expires
func holdLock(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	other := authority.LeaseHolder("another-process", "summary")
	if taken, err := rig.store.Coordination().TryCompressionLock(t.Context(), rig.id, other, authority.CompressionLockTTL); err != nil || !taken {
		t.Fatalf("the other process took no lock (%v)", err)
	}
	return other
}

// endReason returns why the rig's session ended, empty while it goes on
func endReason(t *testing.T, rig *ledgerRig) string {
	t.Helper()
	session, err := rig.store.Get(t.Context(), rig.id)
	if err != nil {
		t.Fatal(err)
	}
	return session.GetEndReason()
}

// Every way a summary returns leaves the store holding no lock of it: deferred before the lock, refused, given up, failed or stored. A lock
// another process holds stays that process's, and a session a summary ended with no continuation is reopened before the lock is taken and
// summarized again unless a live lock holds it (upstream _acquire_compression_lease, _sit_out_lock_contention, _adopt_if_parent_rotated
// and release on every path, agent/conversation_compression.py:2470-2720; the lock-leak assertion of
// test_concurrent_compression_does_not_fork_session, tests/agent/test_compression_concurrent_fork.py:589;
// test_signature_introspection_exception_releases_lock_and_refresher, :1071;
// test_unrelated_interrupted_error_propagates_and_releases_compression_lease, :1774; test_delayed_contender_adopts_unique_rotated_child,
// :839; test_failed_in_place_split_does_not_announce_compaction_complete, :312;
// test_recover_rotated_compression_session_reopens_legacy_orphan and _keeps_parent_closed_with_child,
// tests/agent/test_compression_orphan_recovery.py:11,25)
func TestCompressReleasesItsLockOnEveryReturn(t *testing.T) {
	beside := compressing{trigger: "cleanup", beside: true, idle: time.Minute, ceiling: time.Minute}
	failed := errors.New("the summary model failed")
	for _, c := range []struct {
		name string
		// setup runs once the rig's transcript is stored, and returns the holder that holds the lock after the summary, empty for none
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
		{name: "orphan a live lock keeps closed", ask: beside, reason: "lock",
			setup: func(t *testing.T, rig *ledgerRig, _ *scriptedEngine) string {
				orphanCompression(t, rig)
				return holdLock(t, rig)
			}, check: func(t *testing.T, rig *ledgerRig, _ *run, _ *scriptedEngine) {
				if reason := endReason(t, rig); reason != sessions.EndCompression {
					t.Errorf("an orphan a live lock holds ended %q", reason)
				}
			}},
		{name: "orphan reopened and summarized", ask: beside, stored: true,
			setup: func(t *testing.T, rig *ledgerRig, engine *scriptedEngine) string {
				orphanCompression(t, rig)
				engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return summaryResult(), nil }
				return ""
			}, check: func(t *testing.T, rig *ledgerRig, _ *run, _ *scriptedEngine) {
				if reason := endReason(t, rig); reason != "" {
					t.Errorf("the orphan stayed ended %q", reason)
				}
			}},
		{name: "continued beside the work", ask: beside, reason: "rotated", setup: continueSession},
		{name: "continued and adopted", ask: compressing{trigger: "manual", force: true, bypass: true}, reason: "rotated", stored: true,
			setup: continueSession, check: func(t *testing.T, rig *ledgerRig, r *run, _ *scriptedEngine) {
				if r.sessionID() == rig.id {
					t.Error("the run stayed on the continued session")
				}
			}},
		{name: "not due", ask: compressing{trigger: "preflight"}, reason: "blocked"},
		{name: "engine failed", ask: beside, reason: "blocked", err: failed,
			setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
				engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) { return nil, failed }
				return ""
			}},
		{name: "given up", ask: beside, reason: "timeout", setup: func(_ *testing.T, _ *ledgerRig, engine *scriptedEngine) string {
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
		{name: "lock lost before the store", ask: beside, reason: "failed", setup: lostLock,
			check: func(t *testing.T, _ *ledgerRig, _ *run, engine *scriptedEngine) {
				outcomes := engine.outcomes()
				if len(outcomes) == 0 || !strings.Contains(outcomes[len(outcomes)-1].Failure, "lost its lock") {
					t.Errorf("a summary whose lock was lost settled %v, not as a failure that holds the next one off", outcomes)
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
				t.Error("the engine summarized a summary that does not run")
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
				t.Fatalf("the summary returned %v, not %v", err, c.err)
			}
			if out.reason != c.reason || out.stored != c.stored {
				t.Errorf("the summary came to %q, stored %v, not %q, stored %v", out.reason, out.stored, c.reason, c.stored)
			}
			if got := lockHolder(t, rig); got != holder {
				t.Errorf("after the summary the lock is held by %q, not %q", got, holder)
			}
			if c.check != nil {
				c.check(t, rig, r, engine)
			}
		})
	}
}

// continueSession publishes a continuation of the rig's session, the way another summary that took the lock first does, and leaves no lock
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

// lostLock has the summary lose its lock while the engine runs, another process taking the session, and returns that process's holder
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
			return nil, fmt.Errorf("the other process took no lock (%v)", err)
		}
		return summaryResult(), nil
	}
	return other
}

// An automatic summary that another summary of the session holds off hears who holds the lock, and the session is told of it once; a
// summary the user asked for is answered by whoever asked, and one beside the session's work tells nothing (upstream
// _sit_out_lock_contention, agent/conversation_compression.py:2578-2605; compression_skipped_due_to_lock,
// tests/agent/test_compression_lock_defer.py:150-229; test_preflight_lock_skip_does_not_set_blocked_flag,
// tests/agent/test_preflight_lock_defer.py:58)
func TestADeferredSummaryHearsTheHolderAndIsToldOnce(t *testing.T) {
	rig, r := compressRig(t)
	other := holdLock(t, rig)
	engine := &scriptedEngine{due: true, compress: func(context.Context, *contexts.Request) (*contexts.Result, error) {
		t.Error("the engine summarized while another summary held the session")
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
			t.Fatalf("a %s summary came to %q (%v)", ask.trigger, out.reason, err)
		}
		r.mu.Lock()
		deferred := r.cx.deferred
		r.mu.Unlock()
		if deferred != "lock:"+other {
			t.Errorf("a %s summary was deferred as %q", ask.trigger, deferred)
		}
	}
	if n := told(); n != 1 {
		t.Errorf("the session was told %d times that another summary runs", n)
	}
	if got := lockHolder(t, rig); got != other {
		t.Errorf("the deferred summaries left the lock with %q", got)
	}
}

// The record of a summary another summary's lock held off is the counterpart of upstream's lock_contended attempt record: aborted, the
// session, the trigger, whether the user asked, and the holder (upstream _abort_lease with "lock_contended",
// agent/conversation_compression.py:2604, and _emit_aborted_attempt_telemetry, agent/conversation_compression_telemetry.py:160)
func TestTheContendedRecord(t *testing.T) {
	contended := func(session, holder string, ask compressing) map[string]any {
		return newAttempt(&contexts.Env{Session: session}, nil, ask, "icebath").record(attemptEnd{status: "aborted", split: "aborted",
			failure: "lock_contended", holder: holder}, 0)
	}
	record := contended("s1", "holder-a", compressing{trigger: "preflight"})
	for key, want := range map[string]any{"session_id": "s1", "holder": "holder-a", "trigger_source": "turn_start_threshold", "manual": false,
		"commit_status": "aborted", "split_status": "aborted", "failure_class": "lock_contended", "method": "none"} {
		if record[key] != want {
			t.Errorf("the record has %s %v, not %v", key, record[key], want)
		}
	}
	if id, _ := record["attempt_id"].(string); len(id) != 32 || id == contended("s1", "", compressing{})["attempt_id"] {
		t.Errorf("the record names the attempt %q", id)
	}
	if manual := contended("s1", "", compressing{trigger: "manual", force: true}); manual["manual"] != true || manual["holder"] != nil {
		t.Errorf("a summary the user asked for is recorded as %v", manual)
	}
}
