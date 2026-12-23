package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// admOpen opens a temporary test store, starts an epoch, and creates a test session.
func admOpen(t *testing.T) (*store, authority.Admissions, authority.Epoch, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	return st, ledger{st}, begunEpoch(t, st, "ledger"), authoritySession(t, st)
}

// admInput constructs a local input for session and request with text as payload.
func admInput(epoch authority.Epoch, session, request, text string) authority.Input {
	return authority.Input{Epoch: epoch, Principal: "local:p", Session: session, Request: request, Payload: map[string]any{"text": text}}
}

// admAdmit calls Admit and fails the test on error or unexpected created flag.
func admAdmit(t *testing.T, l authority.Admissions, in authority.Input, created bool) authority.Admission {
	t.Helper()
	row, made, err := l.Admit(t.Context(), in)
	if err != nil || made != created {
		t.Fatalf("Admit(%s) = %+v, %v, %v, want created %v", in.Request, row, made, err, created)
	}
	return row
}

// admClaim claims the queue head for session and verifies it matches id.
func admClaim(t *testing.T, l authority.Admissions, epoch authority.Epoch, session, id string) *authority.ClaimedAdmission {
	t.Helper()
	claimed, moved, err := l.Claim(t.Context(), epoch, session, nil, authority.QueueHead{})
	if err != nil || moved || claimed == nil || claimed.ID != id {
		t.Fatalf("Claim() = %+v, %v, %v, want the input %s", claimed, moved, err, id)
	}
	return claimed
}

// admSettle settles claimed with OutcomeCompleted and no result.
func admSettle(t *testing.T, l authority.Admissions, claimed *authority.ClaimedAdmission) {
	t.Helper()
	if _, err := l.Settle(t.Context(), claimed.Fence(), claimed.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatalf("Settle(%s): %v", claimed.ID, err)
	}
}

// admStatus returns status:outcome for an admission row.
func admStatus(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT status || ':' || COALESCE(outcome, '') FROM admissions WHERE admission_id = ?`, id)
}

// admTail returns role:display_kind:content for the newest active message in session.
func admTail(t *testing.T, st *store, session string) string {
	t.Helper()
	return fencedText(t, st, `SELECT role || ':' || COALESCE(display_kind, '') || ':' || content FROM messages WHERE session_id = ? AND active = 1
		ORDER BY id DESC LIMIT 1`, session)
}

// admActive returns the active message IDs for session in ID order.
func admActive(t *testing.T, st *store, session string) []int64 {
	t.Helper()
	rows, err := readDB(t, st).QueryContext(t.Context(), `SELECT id FROM messages WHERE session_id = ? AND active = 1 ORDER BY id`, session)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := collectIDs(rows)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// admNumber runs a scalar integer query and parses the result.
func admNumber(t *testing.T, st *store, query string, args ...any) int64 {
	t.Helper()
	n, err := strconv.ParseInt(fencedText(t, st, query, args...), 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// admWritten takes ownership of session and appends list.
func admWritten(t *testing.T, st *store, session string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Own(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(t.Context(), session, list...); err != nil {
		t.Fatal(err)
	}
}

// admGuard is a test hosted-room guard that counts calls and optionally rejects callers.
type admGuard struct {
	ready, held, released int
	refuse                bool
}

func (g *admGuard) Ready(context.Context) error {
	g.ready++
	return nil
}

func (g *admGuard) Hold(context.Context, string) (func(), error) {
	g.held++
	if g.refuse {
		return nil, authority.MemberRefused()
	}
	return func() { g.released++ }, nil
}

// Store capabilities report Admissions as supported.
func TestLedgerDeclaresAdmissions(t *testing.T) {
	t.Parallel()
	st, _, _, _ := admOpen(t)
	if !st.Capabilities().Admissions {
		t.Fatal("store does not declare Admissions capability")
	}
}

// Exact retries return the existing row (even with a different client stamp or after completion),
// conflicting payloads or intents fail, sequence numbers increase monotonically, and pre-store checks
// reject invalid inputs without writing.
func TestLedgerReplaysAnExactRetry(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	in := admInput(epoch, session, "req-1", "hello")
	in.Payload = map[string]any{"text": "hello", authority.SurfaceKey: map[string]any{authority.ClientKey: "app-1"}}
	first := admAdmit(t, l, in, true)
	if first.Status != authority.AdmissionQueued || first.Intent != authority.IntentQueue || first.OwnerEpoch != epoch || first.Generation != 0 ||
		first.Seq == 0 || first.Created.IsZero() || !first.Started.IsZero() || first.Attempts != 0 || len(first.ID) != 32 ||
		jsonx.Text(first.Payload.Value("text")) != "hello" || first.Principal != "local:p" || first.Request != "req-1" {
		t.Fatalf("admitted input = %+v", first)
	}
	restamped := in
	restamped.Payload = map[string]any{"text": "hello", authority.SurfaceKey: map[string]any{authority.ClientKey: "app-2"}}
	for _, again := range []authority.Input{in, restamped} {
		if replay := admAdmit(t, l, again, false); replay.ID != first.ID || replay.Seq != first.Seq {
			t.Fatalf("retry returned %+v, want row %s", replay, first.ID)
		}
	}
	changed := in
	changed.Payload = map[string]any{"text": "bye"}
	steer := in
	steer.Intent = authority.IntentSteer
	for _, other := range []authority.Input{changed, steer} {
		if _, _, err := l.Admit(ctx, other); !errors.Is(err, authority.AdmittedConflict()) {
			t.Fatalf("conflicting input with spent request ID returned %v", err)
		}
	}
	second := admAdmit(t, l, admInput(epoch, session, "req-2", "again"), true)
	if second.Seq <= first.Seq {
		t.Fatalf("second input seq = %d after %d", second.Seq, first.Seq)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, first.ID))
	if replay := admAdmit(t, l, in, false); replay.ID != first.ID || replay.Status != authority.AdmissionTerminal ||
		replay.Outcome != authority.OutcomeCompleted {
		t.Fatalf("post-settlement retry returned %+v", replay)
	}
	_, _, err := l.Admit(ctx, admInput(epoch+1, session, "req-3", "x"))
	staleEpoch(t, err, "admission under unheld epoch")
	_, _, err = l.Admit(ctx, admInput(epoch, session, "", "x"))
	refusedWith(t, err, fault.ReasonInvalidParams, "empty request ID")
	bad := admInput(epoch, session, "req-4", "x")
	bad.Intent = "shout"
	_, _, err = l.Admit(ctx, bad)
	refusedWith(t, err, fault.ReasonInvalidParams, "invalid intent")
	_, _, err = l.Admit(ctx, admInput(epoch, "no-such-session", "req-5", "x"))
	refusedWith(t, err, fault.ReasonNotFound, "missing session")
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 2 {
		t.Fatalf("admissions count = %d after refusals, want 2", n)
	}
}

// Sessions cap queued inputs at authority.QueueMax (including behind unknown turns),
// exact replays bypass the cap and gate, and gate refusals write nothing.
func TestLedgerCapsTheQueue(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	var ids []string
	for i := range authority.QueueMax {
		ids = append(ids, admAdmit(t, l, admInput(epoch, session, fmt.Sprintf("req-%d", i), "hi"), true).ID)
	}
	_, _, err := l.Admit(ctx, admInput(epoch, session, "over", "hi"))
	refusedWith(t, err, fault.ReasonQueueFull, "input over queue cap")
	admAdmit(t, l, admInput(epoch, session, "req-0", "hi"), false)
	if _, err := l.Cancel(ctx, epoch, ids[0]); err != nil {
		t.Fatal(err)
	}
	gate := authority.GateRefusal{Reason: "draining", Field: "process", Detail: "the process is stopping"}.Gate()
	gated := admInput(epoch, session, "gated", "hi")
	gated.Gate = gate
	_, _, err = l.Admit(ctx, gated)
	refusedWith(t, err, "draining", "gate-refused input")
	replay := admInput(epoch, session, "req-1", "hi")
	replay.Gate = gate
	admAdmit(t, l, replay, false)
	queued := `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'queued'`
	if n := admNumber(t, st, queued, session); n != authority.QueueMax-1 {
		t.Fatalf("queued inputs = %d after cancel and gate, want %d", n, authority.QueueMax-1)
	}
	claimed := admClaim(t, l, epoch, session, ids[1])
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), ids[1], nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	admAdmit(t, l, admInput(epoch, session, "fill-1", "hi"), true)
	admAdmit(t, l, admInput(epoch, session, "fill-2", "hi"), true)
	_, _, err = l.Admit(ctx, admInput(epoch, session, "over-2", "hi"))
	refusedWith(t, err, fault.ReasonQueueFull, "input over queue cap behind unknown turn")
}

// Claim starts the oldest queued input under a new generation and caller epoch when no turn
// or lineage worker is active, and reports moved=true when the queue head no longer matches.
func TestLedgerClaimsTheQueueInOrder(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "first"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "second"), true)
	c := admAdmit(t, l, admInput(epoch, session, "c", "third"), true)
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(b.ID)); claimed != nil || !moved || err != nil {
		t.Fatalf("claim with stale head = %+v, %v, %v", claimed, moved, err)
	}
	mark := admNumber(t, st, `SELECT COALESCE(MAX(id), 0) FROM messages`)
	first, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(a.ID))
	if err != nil || moved || first == nil || first.ID != a.ID || first.Status != authority.AdmissionStarted || first.OwnerEpoch != epoch ||
		first.Generation != 1 || first.Attempts != 1 || first.Started.IsZero() || first.QueuedEpoch != epoch || first.TranscriptMark != mark {
		t.Fatalf("Claim() = %+v, %v, %v", first, moved, err)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 1 {
		t.Fatalf("session generation = %d after claim, want 1", generation)
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); claimed != nil || moved || err != nil {
		t.Fatalf("claim during active turn = %+v, %v, %v", claimed, moved, err)
	}
	settled, err := l.Settle(ctx, first.Fence(), a.ID, authority.OutcomeCompleted, nil, nil, nil)
	if err != nil || settled.Status != authority.AdmissionTerminal || settled.Outcome != authority.OutcomeCompleted || settled.Settled.IsZero() {
		t.Fatalf("Settle() = %+v, %v", settled, err)
	}
	if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); revision != 1 {
		t.Fatalf("session revision = %d after first settlement, want 1", revision)
	}
	second, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(b.ID))
	if err != nil || moved || second == nil || second.ID != b.ID || second.Generation != 2 {
		t.Fatalf("second Claim() = %+v, %v, %v", second, moved, err)
	}
	admSettle(t, l, second)
	admSettle(t, l, admClaim(t, l, epoch, session, c.ID))
	for _, head := range []authority.QueueHead{{}, authority.HeadAt("")} {
		if claimed, moved, err := l.Claim(ctx, epoch, session, nil, head); claimed != nil || moved || err != nil {
			t.Fatalf("claim on empty queue = %+v, %v, %v", claimed, moved, err)
		}
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(c.ID)); claimed != nil || !moved || err != nil {
		t.Fatalf("claim with stale head after drain = %+v, %v, %v", claimed, moved, err)
	}
	// Running executions on compressed ancestor sessions also block Claim.
	parent := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET end_reason = 'compression', ended_at = 1 WHERE id = ?`, parent)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, parent, session)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('sibling-run', ?, 'compute', ?, 1, 'running', 'digest')`, parent, int64(epoch))
	d := admAdmit(t, l, admInput(epoch, session, "d", "fourth"), true)
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); claimed != nil || moved || err != nil {
		t.Fatalf("claim while ancestor worker running = %+v, %v, %v", claimed, moved, err)
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'sibling-run'`)
	if fourth := admClaim(t, l, epoch, session, d.ID); fourth.Generation != 4 {
		t.Fatalf("fourth claim generation = %d, want 4", fourth.Generation)
	}
	_, _, err = l.Claim(ctx, epoch, session, authority.GateRefusal{Reason: "draining"}.Gate(), authority.QueueHead{})
	refusedWith(t, err, "draining", "gate-refused claim")
	_, _, err = l.Claim(ctx, epoch+1, session, nil, authority.QueueHead{})
	staleEpoch(t, err, "claim under unheld epoch")
}

// Unknown turns and unknown worker executions block claims, cancellations, and rehoming
// until ResolveUnknown resolves the turn with a boundary message.
func TestLedgerHoldsTheQueueBehindAnUnknownTurn(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "do the thing"})
	a := admAdmit(t, l, admInput(epoch, session, "a", "do the thing"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "then this"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	for range 2 {
		if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil || status != authority.AdmissionUnknown {
			t.Fatalf("MarkUnknown() = %s, %v", status, err)
		}
	}
	_, err := l.MarkUnknown(ctx, authority.Fence{Epoch: epoch, Generation: claimed.Generation + 1}, a.ID, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "mark under wrong generation")
	_, _, err = l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	var unknown *fault.UnknownExecution
	if !errors.As(err, &unknown) || unknown.ID != session {
		t.Fatalf("claim behind unknown turn returned %v", err)
	}
	_, err = l.Cancel(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "cancel of unknown turn")
	other := authoritySession(t, st)
	if moved, err := l.RehomeQueued(ctx, epoch, session, other, "local:"); err != nil || len(moved) != 0 {
		t.Fatalf("rehome behind unknown turn moved %v, %v", moved, err)
	}
	if lost, err := l.ListUnknown(ctx); err != nil || len(lost) != 1 || lost[0].ID != a.ID || lost[0].Attempts != 1 || lost[0].Started.IsZero() {
		t.Fatalf("ListUnknown() = %+v, %v", lost, err)
	}
	_, err = l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation+1, "", nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "resolution at wrong generation")
	for range 2 {
		resolved, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", nil)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeInterrupted {
			t.Fatalf("ResolveUnknown() = %+v, %v", resolved, err)
		}
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("transcript tail = %q after resolution", tail)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND display_kind = ?`, session, ledgerFailedTurn); n != 1 {
		t.Fatalf("boundary message count = %d after replayed resolution, want 1", n)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, b.ID))
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('lost-run', ?, 'cron', ?, 2, 'unknown', 'digest')`, session, int64(epoch))
	admAdmit(t, l, admInput(epoch, session, "c", "later"), true)
	_, _, err = l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "claim behind unknown execution")
}

// Reclaim restarts an interrupted turn under the caller's epoch and a new generation,
// terminating prior attempt executions and refusing while other work is active/unknown or owned by a live process.
func TestLedgerReclaimsACutOffTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	gone, goneSelf := openTestStore(t, dir)
	st, _ := openTestStore(t, dir)
	dead := begunEpoch(t, gone, "gone")
	session := authoritySession(t, gone)
	a := admAdmit(t, ledger{gone}, admInput(dead, session, "a", "hello"), true)
	claimed := admClaim(t, ledger{gone}, dead, session, a.ID)
	first := workers.AdmissionExecution(a.ID)
	execute := func(id, status string, epoch authority.Epoch, generation authority.Generation) {
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, 'compute', ?, ?, ?, 'digest')`, id, session, int64(epoch), int64(generation), status)
	}
	execute(first, "running", dead, claimed.Generation)
	if err := goneSelf.Close(); err != nil {
		t.Fatal(err)
	}
	epoch := begunEpoch(t, st, "here")
	l := ledger{st}
	if got := admStatus(t, st, a.ID); got != "unknown:" {
		t.Fatalf("closed-process turn status = %q, want unknown:", got)
	}
	ledgerInsert(t, st, "other", session, "[]", "unknown", "", int64(dead), 1)
	_, _, err := l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "reclaim alongside another unknown turn")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'interrupted' WHERE admission_id = 'other'`)
	ledgerInsert(t, st, "running", session, "[]", "started", "", int64(epoch), 9)
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonSessionBusy, "reclaim alongside a running turn")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'running'`)
	execute("cron-run", "unknown", dead, 1)
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "reclaim alongside an unknown execution")
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'cron-run'`)
	revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
	reclaimed, fence, err := l.Reclaim(ctx, epoch, a.ID)
	if err != nil || reclaimed.Status != authority.AdmissionStarted || reclaimed.OwnerEpoch != epoch || reclaimed.Generation != 2 ||
		reclaimed.Attempts != 2 || fence != (authority.Fence{Epoch: epoch, Generation: 2}) {
		t.Fatalf("Reclaim() = %+v, %+v, %v", reclaimed, fence, err)
	}
	if after := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); after != revision+1 {
		t.Fatalf("session revision = %d after reclaim, want %d", after, revision+1)
	}
	executions := `SELECT status || ':' || owner_epoch || ':' || generation || ':' || session_id FROM worker_executions WHERE execution_id = ?`
	if got := fencedText(t, st, executions, first); !strings.HasPrefix(got, "terminal:") {
		t.Fatalf("first attempt execution = %q, want terminal:", got)
	}
	want := fmt.Sprintf("registered:%d:2:%s", epoch, session)
	if got := fencedText(t, st, executions, first+ledgerAttempt+"2"); got != want {
		t.Fatalf("reserved execution = %q, want %q", got, want)
	}
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "reclaim of running turn")
	if status, err := l.MarkUnknown(ctx, fence, a.ID, nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	again, fence, err := l.Reclaim(ctx, epoch, a.ID)
	if err != nil || again.Generation != 3 || again.Attempts != 3 || fence.Generation != 3 {
		t.Fatalf("same-process reclaim returned %+v, %+v, %v", again, fence, err)
	}
	if got := fencedText(t, st, executions, first+ledgerAttempt+"2"); !strings.HasPrefix(got, "terminal:") {
		t.Fatalf("second attempt execution = %q, want terminal:", got)
	}
	if got := fencedText(t, st, executions, first+ledgerAttempt+"3"); got != fmt.Sprintf("registered:%d:3:%s", epoch, session) {
		t.Fatalf("third attempt execution = %q", got)
	}
	if _, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatalf("reclaimed turn Settle(): %v", err)
	}
	live, _ := openTestStore(t, dir)
	theirs := begunEpoch(t, live, "live")
	mine := authoritySession(t, st)
	ledgerInsert(t, st, "theirs", mine, "[]", "unknown", "", int64(theirs), 1)
	_, _, err = l.Reclaim(ctx, epoch, "theirs")
	refusedWith(t, err, fault.ReasonCoordinationRequired, "reclaim of turn owned by live process")
	_, _, err = l.Reclaim(ctx, epoch, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "reclaim of missing admission")
}

// ReturnClaim reverts an unstarted claim and refuses once an execution is bound to the turn.
func TestLedgerReturnsAClaim(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "hello"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
	for range 2 {
		back, err := l.ReturnClaim(ctx, claimed.Fence(), a.ID, claimed.QueuedEpoch)
		if err != nil || back.Status != authority.AdmissionQueued || back.Generation != 0 || back.OwnerEpoch != epoch || back.Attempts != 0 ||
			!back.Started.IsZero() || back.Seq != a.Seq {
			t.Fatalf("ReturnClaim() = %+v, %v", back, err)
		}
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 0 {
		t.Fatalf("session generation = %d after return, want 0", generation)
	}
	if after := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); after != revision {
		t.Fatalf("ReturnClaim changed revision from %d to %d", revision, after)
	}
	claimed = admClaim(t, l, epoch, session, a.ID)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('bound', ?, 'compute', ?, ?, 'registered', 'digest')`, session, int64(epoch), int64(claimed.Generation))
	_, err := l.ReturnClaim(ctx, claimed.Fence(), a.ID, claimed.QueuedEpoch)
	refusedWith(t, err, fault.ReasonStaleGeneration, "return of claim bound to execution")
}

// Steering inputs settle according to delivery and turn outcome, or requeue when undelivered.
// Settle compacts the stored result and SettledResult restores it.
func TestLedgerSettlesTheTurnAndItsPassedInputs(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "hi"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "also"), true)
	c := admAdmit(t, l, admInput(epoch, session, "c", "later"), true)
	d := admAdmit(t, l, admInput(epoch, session, "d", "more"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	fence := claimed.Fence()
	passed, fresh, err := l.Steer(ctx, fence, b.ID)
	if err != nil || !fresh || passed.Status != authority.AdmissionTerminal || passed.Outcome != authority.OutcomeSteering ||
		passed.Generation != fence.Generation || !passed.Settled.IsZero() {
		t.Fatalf("Steer() = %+v, %v, %v", passed, fresh, err)
	}
	if again, fresh, err := l.Steer(ctx, fence, b.ID); err != nil || fresh || again.ID != b.ID {
		t.Fatalf("replayed steer = %+v, %v, %v", again, fresh, err)
	}
	_, _, err = l.Steer(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, c.ID)
	refusedWith(t, err, fault.ReasonSessionIdle, "steer to inactive turn")
	_, _, err = l.Steer(ctx, fence, a.ID)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "steer of running turn")
	_, err = l.Cancel(ctx, epoch, b.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "cancel of steered input")
	if _, _, err := l.Steer(ctx, fence, c.ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		if moved, err := l.RevertSteer(ctx, fence, c.ID); err != nil || moved != want {
			t.Fatalf("RevertSteer() = %v, %v, want %v", moved, err, want)
		}
	}
	if got := admStatus(t, st, c.ID); got != "queued:" {
		t.Fatalf("reverted input status = %q, want queued:", got)
	}
	result := map[string]any{"result": map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "earlier"},
		map[string]any{"role": "assistant", "content": "old reply"},
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "hello"},
	}, "final_response": "hello", "tools": []any{"a tool list"}}}
	if _, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, result, map[string]bool{b.ID: true}, nil); err != nil {
		t.Fatal(err)
	}
	stored := fencedText(t, st, `SELECT result_json FROM admissions WHERE admission_id = ?`, a.ID)
	if !strings.Contains(stored, `"reply_ref":0`) || strings.Contains(stored, "earlier") || strings.Contains(stored, "a tool list") ||
		strings.Contains(stored, `"content":"hello"`) || !strings.Contains(stored, `"content":null`) {
		t.Fatalf("stored result = %s", stored)
	}
	for _, owner := range []*authority.Fence{nil, &fence} {
		got, err := l.SettledResult(ctx, a.ID, owner)
		if err != nil || got == nil || got.Admission.ID != a.ID || got.Result == nil {
			t.Fatalf("SettledResult() = %+v, %v", got, err)
		}
		inner, _ := got.Result.Value("result").(*jsonx.Object)
		messages, _ := inner.Value("messages").([]any)
		if _, kept := got.Result.Get("_stored"); kept || len(messages) != 1 || jsonx.Text(messages[0].(*jsonx.Object).Value("content")) != "hello" ||
			inner.Value("_messages_are_turn_suffix") != true {
			t.Fatalf("restored settled result = %s", jsonx.Text(got.Result))
		}
	}
	if got := admStatus(t, st, b.ID); got != "terminal:steered" {
		t.Fatalf("delivered steering input status = %q, want terminal:steered", got)
	}
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "second Settle")
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCancelled, nil, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "invalid settlement outcome")
	wrong := authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}
	_, err = l.SettledResult(ctx, a.ID, &wrong)
	refusedWith(t, err, fault.ReasonStaleGeneration, "SettledResult under wrong fence")
	second := admClaim(t, l, epoch, session, c.ID)
	e := admAdmit(t, l, admInput(epoch, session, "e", "last"), true)
	for _, id := range []string{d.ID, e.ID} {
		if _, _, err := l.Steer(ctx, second.Fence(), id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.MarkUnknown(ctx, second.Fence(), c.ID, map[string]bool{d.ID: true, e.ID: false}); err != nil {
		t.Fatal(err)
	}
	if got := admStatus(t, st, d.ID) + " " + admStatus(t, st, e.ID); got != "terminal:interrupted queued:" {
		t.Fatalf("steering inputs after unknown turn = %q", got)
	}
	owner := second.Fence()
	if got, err := l.SettledResult(ctx, c.ID, &owner); err != nil || got == nil || got.Result != nil {
		t.Fatalf("owner SettledResult on unsettled turn = %+v, %v", got, err)
	}
	if got, err := l.SettledResult(ctx, c.ID, nil); err != nil || got != nil {
		t.Fatalf("SettledResult on unsettled turn = %+v, %v", got, err)
	}
	if _, err := l.ResolveUnknown(ctx, epoch, c.ID, owner.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	_, err = l.SettledResult(ctx, c.ID, &owner)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "owner SettledResult on terminal turn without result")
}

// Turn boundaries write to the newest continuation transcript, updating same-turn boundaries
// above TranscriptMark, and omitting notices when ResolveUnknown commits a captured result.
func TestLedgerBoundaryClosesTheTurnOnTheNewestTranscript(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	child := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET end_reason = 'compression', ended_at = 1 WHERE id = ?`, session)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, session, child)
	admWritten(t, st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "continue"})
	boundaries := func() int64 {
		return admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND display_kind = ?`, child, ledgerFailedTurn)
	}
	turn := func(request string) *authority.ClaimedAdmission {
		return admClaim(t, l, epoch, session, admAdmit(t, l, admInput(epoch, session, request, "continue"), true).ID)
	}
	first := turn("a")
	stopped := &authority.TurnBoundary{Notice: "You stopped this turn.", Display: map[string]any{"error": "stopped"}}
	if _, err := l.Settle(ctx, first.Fence(), first.ID, authority.OutcomeInterrupted, nil, nil, stopped); err != nil {
		t.Fatal(err)
	}
	if tail := admTail(t, st, child); tail != "assistant:"+ledgerFailedTurn+":You stopped this turn." {
		t.Fatalf("newest transcript tail = %q", tail)
	}
	if card := fencedText(t, st, `SELECT display_metadata FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, child); card != `{"error":"stopped"}` {
		t.Fatalf("boundary display_metadata = %q", card)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 {
		t.Fatalf("compressed parent message count = %d, want 0", n)
	}
	second := turn("b")
	admWritten(t, st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Send it again.", Display: ledgerFailedTurn})
	mark := second.TranscriptMark
	if _, err := l.Settle(ctx, second.Fence(), second.ID, authority.OutcomeInterrupted, nil, nil,
		&authority.TurnBoundary{Notice: "Stopped.", ReplaceAfter: &mark}); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 2 || tail != "assistant:"+ledgerFailedTurn+":Stopped." {
		t.Fatalf("boundary was not replaced: count=%d tail=%q", n, tail)
	}
	if card := fencedText(t, st, `SELECT COALESCE(display_metadata, '') FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, child); card != "" {
		t.Fatalf("replaced boundary retained display_metadata %q", card)
	}
	third := turn("c")
	later := third.TranscriptMark
	if _, err := l.Settle(ctx, third.Fence(), third.ID, authority.OutcomeFailed, nil, nil, &authority.TurnBoundary{ReplaceAfter: &later}); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 3 || tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("prior boundary was overwritten: count=%d tail=%q", n, tail)
	}
	lost := func(request string) *authority.ClaimedAdmission {
		claimed := turn(request)
		if _, err := l.MarkUnknown(ctx, claimed.Fence(), claimed.ID, nil); err != nil {
			t.Fatal(err)
		}
		return claimed
	}
	quiet := lost("d")
	if _, err := l.ResolveUnknown(ctx, epoch, quiet.ID, quiet.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	if n := boundaries(); n != 3 {
		t.Fatalf("empty-notice resolution wrote boundary on closed tail: count=%d", n)
	}
	told := lost("e")
	if _, err := l.ResolveUnknown(ctx, epoch, told.ID, told.Generation, "Dropped by you.", nil); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 4 || tail != "assistant:"+ledgerFailedTurn+":Dropped by you." {
		t.Fatalf("notice missing: count=%d tail=%q", n, tail)
	}
	captured := lost("f")
	resolved, err := l.ResolveUnknown(ctx, epoch, captured.ID, captured.Generation, "Dropped by you.",
		&authority.CapturedResult{Outcome: authority.OutcomeCompleted, Result: map[string]any{"result": map[string]any{"final_response": "done"}}})
	if err != nil || resolved.Outcome != authority.OutcomeCompleted {
		t.Fatalf("captured ResolveUnknown = %+v, %v", resolved, err)
	}
	if n := boundaries(); n != 4 {
		t.Fatalf("notice written alongside captured result: count=%d", n)
	}
	if got, err := l.SettledResult(ctx, captured.ID, nil); err != nil || got == nil || got.Result == nil {
		t.Fatalf("captured result = %+v, %v", got, err)
	}
	refused := lost("g")
	_, err = l.ResolveUnknown(ctx, epoch, refused.ID, refused.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeCancelled,
		Result: map[string]any{}})
	refusedWith(t, err, fault.ReasonInvalidParams, "invalid captured outcome")
}

// Recover transitions retired-epoch work only, leaving the current epoch's work untouched.
func TestLedgerRecoverTakesOverEndedEpochsOnly(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	fencedExec(t, st, `INSERT INTO runtime_epochs (holder, instance, began_at, retired_at) VALUES ('gone-process', 'old', 1, 2)`)
	old := admNumber(t, st, `SELECT epoch FROM runtime_epochs WHERE holder = 'gone-process'`)
	ledgerInsert(t, st, "lost", session, "[]", "started", "", old, 1)
	ledgerInsert(t, st, "passed", session, "[]", "terminal", authority.Steering, old, 1)
	ledgerInsert(t, st, "mine", session, "[]", "started", "", int64(epoch), 2)
	for _, run := range [][4]any{{"old-run", "compute", old, "running"}, {"old-child", "child", old, "running"},
		{"my-run", "compute", int64(epoch), "running"}} {
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, ?, ?, 1, ?, 'digest')`, run[0], session, run[1], run[2], run[3])
	}
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 1 {
		t.Fatalf("Recover() = %d, %v", marked, err)
	}
	for id, want := range map[string]string{"lost": "unknown:", "passed": "terminal:interrupted", "mine": "started:"} {
		if got := admStatus(t, st, id); got != want {
			t.Errorf("input %s status = %q, want %q", id, got, want)
		}
	}
	for id, want := range map[string]string{"old-run": "unknown", "old-child": "terminal", "my-run": "running"} {
		if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = ?`, id); got != want {
			t.Errorf("execution %s status = %q, want %q", id, got, want)
		}
	}
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 0 {
		t.Fatalf("second Recover() = %d, %v, want 0", marked, err)
	}
	_, err := l.Recover(ctx, epoch+5)
	staleEpoch(t, err, "recovery under unheld epoch")
}

// RehomeQueued moves queued inputs for a principal prefix and RetargetAutomation retargets queued
// automation inputs while preserving IDs, queue order, and exact retries.
func TestLedgerRehomesAndRetargetsQueuedInputs(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	chat := func(session, request string) authority.Input {
		in := admInput(epoch, session, request, "from the chat")
		in.Principal = authority.PrincipalMessaging.With("telegram")
		return in
	}
	x := admAdmit(t, l, chat(session, "x"), true)
	y := admAdmit(t, l, chat(session, "y"), true)
	mine := admAdmit(t, l, admInput(epoch, session, "mine", "here"), true)
	moved, err := l.RehomeQueued(ctx, epoch, session, other, authority.PrincipalMessaging.Prefix())
	if err != nil || !slices.Equal(moved, []string{x.ID, y.ID}) {
		t.Fatalf("RehomeQueued() = %v, %v", moved, err)
	}
	if rows, err := l.List(ctx, other, true); err != nil || len(rows) != 2 || rows[0].ID != x.ID || rows[0].Seq != x.Seq {
		t.Fatalf("target session pending = %+v, %v", rows, err)
	}
	if rows, err := l.List(ctx, session, true); err != nil || len(rows) != 1 || rows[0].ID != mine.ID {
		t.Fatalf("source session pending = %+v, %v", rows, err)
	}
	if replay := admAdmit(t, l, chat(other, "x"), false); replay.ID != x.ID {
		t.Fatalf("moved input retry = %+v", replay)
	}
	if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = ?`, x.ID); lineage != `["`+other+`"]` {
		t.Fatalf("moved input lineage = %s", lineage)
	}
	for _, id := range []string{session, other} {
		if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id); revision != 1 {
			t.Fatalf("session %s revision = %d after rehome, want 1", id, revision)
		}
	}
	_, err = l.RehomeQueued(ctx, epoch, session, other, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "rehome with empty principal prefix")
	_, err = l.RehomeQueued(ctx, epoch, session, "missing", "local:")
	refusedWith(t, err, fault.ReasonNotFound, "rehome to missing session")
	automated := func(request, target string) authority.Input {
		in := admInput(epoch, session, request, "tick")
		in.Payload = map[string]any{"text": "tick", "local_automation_v1": map[string]any{"target": target}}
		return in
	}
	tick := admAdmit(t, l, automated("tick", "old-target"), true)
	admAdmit(t, l, automated("stay", "elsewhere"), true)
	moved, err = l.RetargetAutomation(ctx, epoch, session, "local:p", []string{"old-target"}, other)
	if err != nil || !slices.Equal(moved, []string{tick.ID}) {
		t.Fatalf("RetargetAutomation() = %v, %v", moved, err)
	}
	got, err := l.Get(ctx, tick.ID)
	if err != nil || got == nil || got.Session != session || jsonx.Text(got.Payload.Value("local_automation_v1").(*jsonx.Object).Value("target")) != other {
		t.Fatalf("retargeted input = %+v, %v", got, err)
	}
	if replay := admAdmit(t, l, automated("tick", other), false); replay.ID != tick.ID {
		t.Fatalf("retargeted input retry = %+v", replay)
	}
	if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); revision != 2 {
		t.Fatalf("session revision = %d after retarget, want 2", revision)
	}
	_, err = l.RetargetAutomation(ctx, epoch, session, "local:p", []string{""}, other)
	refusedWith(t, err, fault.ReasonInvalidParams, "retarget with empty target")
	claimed := admClaim(t, l, epoch, session, mine.ID)
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), mine.ID, nil); err != nil {
		t.Fatal(err)
	}
	admAdmit(t, l, automated("tock", "old-target"), true)
	if moved, err := l.RetargetAutomation(ctx, epoch, session, "local:p", []string{"old-target"}, other); err != nil || len(moved) != 0 {
		t.Fatalf("retarget behind unknown turn moved %v, %v", moved, err)
	}
}

// Ledger read methods query live admissions and retired tombstones as specified by contract.
func TestLedgerReadsTheLedger(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	marked := func(request string, n int) authority.Input {
		in := admInput(epoch, session, request, request)
		in.Payload = map[string]any{"text": request, "resume_v1": map[string]any{"n": n}}
		return in
	}
	a := admAdmit(t, l, marked("a", 1), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	c := admAdmit(t, l, marked("c", 2), true)
	admSettle(t, l, admClaim(t, l, epoch, session, a.ID))
	if found, err := l.Find(ctx, "local:p", session, "b"); err != nil || found == nil || found.ID != b.ID {
		t.Fatalf("Find() = %+v, %v", found, err)
	}
	if found, err := l.Find(ctx, "local:p", session, "absent"); err != nil || found != nil {
		t.Fatalf("Find(nonexistent) = %+v, %v", found, err)
	}
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('gone-1', 99, 'idem', 'api:key', 'deleted', 'd', 'queue', 'completed', 1, 1, NULL, 60)`)
	if got, err := l.Get(ctx, "gone-1"); err != nil || got == nil || got.Retired.IsZero() || got.Status != authority.AdmissionTerminal {
		t.Fatalf("Get(retired) = %+v, %v", got, err)
	}
	if got, err := l.Get(ctx, "missing"); err != nil || got != nil {
		t.Fatalf("Get(missing) = %+v, %v", got, err)
	}
	ids := func(rows []authority.Admission, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range rows {
			out = append(out, row.ID)
		}
		return strings.Join(out, ",")
	}
	if got, want := ids(l.List(ctx, session, true)), b.ID+","+c.ID; got != want {
		t.Fatalf("pending list = %s, want %s", got, want)
	}
	if got, want := ids(l.List(ctx, session, false)), a.ID+","+b.ID+","+c.ID; got != want {
		t.Fatalf("full list = %s, want %s", got, want)
	}
	if _, err := l.Cancel(ctx, epoch, c.ID); err != nil {
		t.Fatal(err)
	}
	if latest, err := l.Latest(ctx, session, "resume_v1"); err != nil || latest == nil || latest.ID != c.ID {
		t.Fatalf("Latest() = %+v, %v", latest, err)
	}
	if latest, err := l.Latest(ctx, session, "nothing_v1"); err != nil || latest != nil {
		t.Fatalf("Latest(absent marker) = %+v, %v", latest, err)
	}
	request := "idem"
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Session: &session})); got != a.ID+","+b.ID+","+c.ID {
		t.Fatalf("Match(session) = %s", got)
	}
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Request: &request, Retired: true})); got != "gone-1" {
		t.Fatalf("Match(retired=true) = %q, want gone-1", got)
	}
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Request: &request})); got != "" {
		t.Fatalf("Match(retired=false) = %q, want empty", got)
	}
	if targets, err := l.PendingTargets(ctx, []authority.AdmissionStatus{authority.AdmissionQueued}, nil); err != nil || !targets[session] ||
		len(targets) != 1 {
		t.Fatalf("PendingTargets() = %v, %v", targets, err)
	}
	api := authority.Principal("api:key")
	if targets, err := l.PendingTargets(ctx, []authority.AdmissionStatus{authority.AdmissionQueued}, &api); err != nil || len(targets) != 0 {
		t.Fatalf("PendingTargets(other principal) = %v, %v", targets, err)
	}
	if targets, err := l.PendingTargets(ctx, nil, nil); err != nil || len(targets) != 0 {
		t.Fatalf("PendingTargets(empty statuses) = %v, %v", targets, err)
	}
	other := authoritySession(t, st)
	for _, check := range []struct {
		sessions []string
		statuses []authority.AdmissionStatus
		want     bool
	}{
		{[]string{session}, []authority.AdmissionStatus{authority.AdmissionQueued}, true},
		{[]string{session}, []authority.AdmissionStatus{authority.AdmissionStarted}, false},
		{[]string{other}, nil, false},
		{nil, nil, true},
	} {
		if got, err := l.HasPending(ctx, check.sessions, check.statuses); err != nil || got != check.want {
			t.Fatalf("HasPending(%v, %v) = %v, %v", check.sessions, check.statuses, got, err)
		}
	}
	if busy, err := l.Busy(ctx, session, session); err != nil || !busy {
		t.Fatalf("Busy(queued) = %v, %v", busy, err)
	}
	if busy, err := l.Busy(ctx, other, other); err != nil || busy {
		t.Fatalf("Busy(idle) = %v, %v", busy, err)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('other-run', ?, 'compute', ?, 1, 'registered', 'digest')`, other, int64(epoch))
	if busy, err := l.Busy(ctx, session+"x", other); err != nil || !busy {
		t.Fatalf("Busy(live execution) = %v, %v", busy, err)
	}
	if terminal, err := l.TerminalIDs(ctx, []string{a.ID, b.ID, c.ID, "gone-1", "missing"}); err != nil || len(terminal) != 3 ||
		!terminal[a.ID] || !terminal[c.ID] || !terminal["gone-1"] {
		t.Fatalf("TerminalIDs() = %v, %v", terminal, err)
	}
	if lost, err := l.ListUnknown(ctx); err != nil || len(lost) != 0 {
		t.Fatalf("ListUnknown() = %+v, %v", lost, err)
	}
	hook := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET surface = 'webhook' WHERE id = ?`, hook)
	signed := admInput(epoch, hook, "hook-1", "event")
	signed.Payload = map[string]any{"text": "event", "native_text_v1": map[string]any{"source": map[string]any{"platform": "webhook", "chat_id": "chat-1"}}}
	follow := admInput(epoch, hook, "hook-2", "done")
	follow.Payload = map[string]any{"text": "done", "native_text_v1": map[string]any{"source": map[string]any{"platform": "webhook", "chat_id": "chat-1"},
		"automation": map[string]any{"kind": "watch"}}}
	w := admAdmit(t, l, signed, true)
	admAdmit(t, l, follow, true)
	if payloads, err := l.WebhookPayloads(ctx, "chat-1"); err != nil || len(payloads) != 1 || jsonx.Text(payloads[0].Value("text")) != "event" {
		t.Fatalf("WebhookPayloads() = %v, %v", payloads, err)
	}
	admSettle(t, l, admClaim(t, l, epoch, hook, w.ID))
	if open, err := l.UnfinalizedWebhooks(ctx); err != nil || !slices.Equal(open, []string{w.ID}) {
		t.Fatalf("UnfinalizedWebhooks() = %v, %v", open, err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 5 WHERE id = ?`, hook)
	if open, err := l.UnfinalizedWebhooks(ctx); err != nil || len(open) != 0 {
		t.Fatalf("UnfinalizedWebhooks() after end = %v, %v", open, err)
	}
}

// Admission extras run in-transaction after queue cap and gate checks, rolling back everything on refusal.
func TestLedgerRunsTheExtrasOfAnInput(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	tick := admAdmit(t, l, admInput(epoch, session, "tick", "tick"), true)
	next := admInput(epoch, session, "next", "next")
	next.Supersedes = tick.ID
	admAdmit(t, l, next, true)
	if got := admStatus(t, st, tick.ID); got != "terminal:cancelled" {
		t.Fatalf("superseded input status = %q, want terminal:cancelled", got)
	}
	late := admInput(epoch, session, "late", "late")
	late.Supersedes = tick.ID
	_, _, err := l.Admit(ctx, late)
	refusedWith(t, err, fault.ReasonStaleGeneration, "supersede of non-queued input")
	old := admAdmit(t, l, admInput(epoch, session, "old", "old"), true)
	fresh := admInput(epoch, session, "fresh", "fresh")
	fresh.Replaces = old.ID
	admAdmit(t, l, fresh, true)
	admAdmit(t, l, fresh, false)
	if got := admStatus(t, st, old.ID); got != "terminal:cancelled" {
		t.Fatalf("replaced input status = %q, want terminal:cancelled", got)
	}
	misnamed := fresh
	misnamed.Replaces = tick.ID
	_, _, err = l.Admit(ctx, misnamed)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "replay specifying wrong replaced input")
	again := admInput(epoch, session, "again", "again")
	again.Replaces = old.ID
	_, _, err = l.Admit(ctx, again)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "replacement of non-queued input")
	api := func(session, request string, own bool) authority.Input {
		in := admInput(epoch, session, request, "api")
		in.Principal = authority.PrincipalAPI.With("key-1")
		in.Target = &authority.APITarget{Settings: map[string]any{"model": "model-a"}, ClientKey: own}
		return in
	}
	admAdmit(t, l, api(session, "idem-1", true), true)
	if model := fencedText(t, st, `SELECT json_extract(model_config, '$.api_settings.model') FROM sessions WHERE id = ?`, session); model != "model-a" {
		t.Fatalf("session api_settings.model = %q, want model-a", model)
	}
	other := authoritySession(t, st)
	_, _, err = l.Admit(ctx, api(other, "idem-1", true))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "API request ID reused on second session")
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('spent', 5, 'idem-2', 'api:key-1', 'deleted', 'd', 'queue', 'completed', 1, 1, NULL, 60)`)
	_, _, err = l.Admit(ctx, api(other, "idem-2", true))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "client key spent by deleted session")
	admAdmit(t, l, api(other, "idem-2", false), true)
	folding := func(request string) authority.Admission {
		in := admInput(epoch, other, request, "done "+request)
		in.Payload = map[string]any{"text": "done " + request, "native_text_v1": map[string]any{"automation": map[string]any{"identities": []any{request}}}}
		return admAdmit(t, l, in, true)
	}
	f1, f2 := folding("f1"), folding("f2")
	batch := admInput(epoch, other, "batch", "batch")
	batch.Fold = &authority.QueuedFold{Admission: f1.ID, Skip: []string{f2.ID}}
	admAdmit(t, l, batch, true)
	if got := admStatus(t, st, f1.ID); got != "terminal:cancelled" {
		t.Fatalf("folded completion status = %q, want terminal:cancelled", got)
	}
	folded := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, f1.ID)
	if !strings.Contains(folded, ledgerFolded) || strings.Contains(folded, "identities") {
		t.Fatalf("folded completion payload = %s", folded)
	}
	f3 := folding("f3")
	folding("f4")
	stale := admInput(epoch, other, "stale-batch", "batch")
	stale.Fold = &authority.QueuedFold{Admission: f3.ID}
	_, _, err = l.Admit(ctx, stale)
	refusedWith(t, err, fault.ReasonStaleGeneration, "fold targeting non-tail completion")
	guard := &admGuard{}
	hosted := admInput(epoch, session, "hosted-1", "from a member")
	hosted.Hosted = guard
	admAdmit(t, l, hosted, true)
	if guard.ready != 1 || guard.held != 1 || guard.released != 1 {
		t.Fatalf("member guard calls = %+v", guard)
	}
	guard.refuse = true
	refusedMember := admInput(epoch, session, "hosted-2", "from a revoked member")
	refusedMember.Hosted = guard
	_, _, err = l.Admit(ctx, refusedMember)
	refusedWith(t, err, fault.ReasonPermissionDenied, "revoked member input")
	hosted.Hosted = guard
	admAdmit(t, l, hosted, false)
	for request, want := range map[string]int64{"late": 0, "again": 0, "stale-batch": 0, "hosted-2": 0, "batch": 1} {
		if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = ?`, request); n != want {
			t.Errorf("admissions count for %s = %d, want %d", request, n, want)
		}
	}
}

// /retry rewrites the transcript in-transaction (replacing active rows or rewinding to a summary
// carrier) and returns RetryRewriteRefused on stale plans, changed targets, or active turn leases.
func TestLedgerRewritesTheTranscriptOfARetry(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply"})
	planned := admActive(t, st, session)
	replace := admInput(epoch, session, "retry-1", "first")
	replace.Rewrite = authority.ActiveReplace{Session: session, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "first"}},
		Active: planned}
	admAdmit(t, l, replace, true)
	if active := admActive(t, st, session); len(active) != 1 || slices.Contains(planned, active[0]) || admTail(t, st, session) != "user::first" {
		t.Fatalf("active transcript after replace = %v ending %q", active, admTail(t, st, session))
	}
	moved := admInput(epoch, session, "retry-2", "first")
	moved.Rewrite = &authority.ActiveReplace{Session: session, Active: planned}
	_, _, err := l.Admit(ctx, moved)
	var refused *authority.RetryRewriteRefused
	if !errors.As(err, &refused) || refused.Session != session || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("replace on moved transcript returned %v", err)
	}
	carrier := contexts.PriorHeader + "\nsend it again\n\n" + contexts.Delimiter + "\n" + contexts.Handoff + " earlier turns\n" + contexts.EndMarker
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: carrier, Summary: true},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer"})
	active := admActive(t, st, session)
	target := active[len(active)-2]
	changed := admInput(epoch, session, "retry-3", "send it again")
	changed.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "something else"}
	if _, _, err := l.Admit(ctx, changed); !errors.As(err, &refused) {
		t.Fatalf("rewind to changed message returned %v", err)
	}
	holder := st.self() + ":turn"
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES
		((SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?), ?, 1, 9e9)`, session, holder)
	leased := admInput(epoch, session, "retry-4", "send it again")
	leased.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "send it again"}
	if _, _, err := l.Admit(ctx, leased); !errors.As(err, &refused) {
		t.Fatalf("rewind under live turn lease returned %v", err)
	}
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE holder = ?`, holder)
	rewind := admInput(epoch, session, "retry-5", "send it again")
	rewind.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "send it again"}
	admAdmit(t, l, rewind, true)
	after := admActive(t, st, session)
	if len(after) != len(active)-1 || after[len(after)-2] != active[0] {
		t.Fatalf("active transcript after rewind = %v, before = %v", after, active)
	}
	kept := fencedText(t, st, `SELECT model_only || ':' || display_kind || ':' || summary || ':' || content FROM messages WHERE id = ?`, after[len(after)-1])
	if kept != "1:hidden:1:"+contexts.HandoffOnly(carrier) {
		t.Fatalf("preserved handoff = %q", kept)
	}
	if n := admNumber(t, st, `SELECT rewind_count FROM sessions WHERE id = ?`, session); n != 1 {
		t.Fatalf("rewind_count = %d, want 1", n)
	}
	for request, want := range map[string]int64{"retry-1": 1, "retry-2": 0, "retry-3": 0, "retry-4": 0, "retry-5": 1} {
		if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = ?`, request); n != want {
			t.Errorf("admissions count for %s = %d, want %d", request, n, want)
		}
	}
}

// CompactAPIPayloads replaces inline images with digest references and clears non-Responses client
// history while preserving payload digests.
func TestLedgerCompactsSettledAPIPayloads(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	image := []byte("image bytes")
	sum := sha256.Sum256(image)
	digest := hex.EncodeToString(sum[:])
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
	chat := admInput(epoch, session, "chat:1", "")
	chat.Principal = "api:key"
	chat.Payload = map[string]any{
		"text": []any{map[string]any{"type": "text", "text": "look"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}},
		"api_turn_v1": map[string]any{"media": []any{map[string]any{"path": "/media/x.png", "sha256": digest}},
			"history": []any{map[string]any{"role": "user", "content": "before"}}},
	}
	responses := admInput(epoch, session, "responses:1", "plain")
	responses.Principal = "api:key"
	responses.Payload = map[string]any{"text": "plain", "api_turn_v1": map[string]any{"history": []any{map[string]any{"role": "user", "content": "saved"}}}}
	first := admAdmit(t, l, chat, true)
	second := admAdmit(t, l, responses, true)
	admSettle(t, l, admClaim(t, l, epoch, session, first.ID))
	admSettle(t, l, admClaim(t, l, epoch, session, second.ID))
	candidates, err := l.CompactionCandidates(ctx)
	if err != nil || !slices.Equal(candidates, []string{first.ID}) {
		t.Fatalf("CompactionCandidates() = %v, %v", candidates, err)
	}
	if n, err := l.CompactAPIPayloads(ctx, append(candidates, second.ID, "missing")); err != nil || n != 1 {
		t.Fatalf("CompactAPIPayloads() = %d, %v", n, err)
	}
	stored := `SELECT json_extract(payload_json, '$.text[1].image_url.url') || ':' || json_type(payload_json, '$.api_turn_v1.history')
		FROM admissions WHERE admission_id = ?`
	if got := fencedText(t, st, stored, first.ID); got != ledgerRetained+digest+":null" {
		t.Fatalf("compacted payload = %q", got)
	}
	if got := fencedText(t, st, `SELECT json_type(payload_json, '$.api_turn_v1.history') FROM admissions WHERE admission_id = ?`, second.ID); got != "array" {
		t.Fatalf("Responses history type = %q, want array", got)
	}
	if candidates, err := l.CompactionCandidates(ctx); err != nil || len(candidates) != 0 {
		t.Fatalf("CompactionCandidates() after compaction = %v, %v", candidates, err)
	}
	admAdmit(t, l, chat, false)
	if n, err := l.CompactAPIPayloads(ctx, nil); err != nil || n != 0 {
		t.Fatalf("CompactAPIPayloads(nil) = %d, %v", n, err)
	}
}

// Non-terminal admissions retain their media, API admissions retain media permanently, hosted prompts
// retain documents under root, and messages retain media mentioned by digest tail.
func TestLedgerKeepsMediaHeldByInputsAndHistory(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	root := t.TempDir()
	da, db, dc, dd, de := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("e", 64)
	ref := func(path, digest string) map[string]any { return map[string]any{"path": path, "sha256": digest} }
	settled := admInput(epoch, session, "settled", "s")
	settled.Payload = map[string]any{"text": "s", "native_text_v1": map[string]any{"media": []any{ref("/m/b.png", db)}}}
	api := admInput(epoch, session, "api", "api")
	api.Principal = "api:key"
	api.Payload = map[string]any{"text": "api", "api_turn_v1": map[string]any{"media": []any{ref("/m/c.png", dc)}}}
	for _, in := range []authority.Input{settled, api} {
		admSettle(t, l, admClaim(t, l, epoch, session, admAdmit(t, l, in, true).ID))
	}
	queued := admInput(epoch, session, "queued", "q")
	queued.Payload = map[string]any{"text": "q", "attachments_v1": map[string]any{"media": []any{ref("/m/a.png", da)}}}
	document := filepath.Join(root, dd, "doc.txt")
	hosted := admInput(epoch, session, "hosted:1", "look\n[Shared attachment] file: "+document+"\n")
	admAdmit(t, l, queued, true)
	admAdmit(t, l, hosted, true)
	refs := []*jsonx.Object{jsonx.NewObject("path", "/m/a.png", "sha256", da), jsonx.NewObject("path", "/m/b.png", "sha256", db),
		jsonx.NewObject("path", "/m/c.png", "sha256", dc), jsonx.NewObject("path", document, "sha256", dd),
		jsonx.NewObject("path", "/m/e.png", "sha256", de)}
	unheld := func(after int64, retain bool) string {
		t.Helper()
		answer, err := l.UnheldMedia(ctx, refs, after, retain, root)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, reference := range answer.Candidates {
			paths = append(paths, jsonx.Text(reference.Value("path")))
		}
		return strings.Join(paths, ",")
	}
	if got := unheld(0, false); got != "/m/b.png,/m/e.png" {
		t.Fatalf("unheld media = %s", got)
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "see " + db + "/b.png"})
	mark := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	if got := unheld(0, true); got != "/m/e.png" {
		t.Fatalf("unheld media after mention = %s", got)
	}
	if got := unheld(mark, true); got != "/m/b.png,/m/e.png" {
		t.Fatalf("unheld media after mark = %s", got)
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: `{"p":"C:\\m\\` + de + `\\e.png"}`})
	last, mentioned, err := l.HistoryMentions(ctx, refs)
	if err != nil || last != admNumber(t, st, `SELECT MAX(id) FROM messages`) || len(mentioned) != 2 || !mentioned["/m/b.png"] || !mentioned["/m/e.png"] {
		t.Fatalf("HistoryMentions() = %d, %v, %v", last, mentioned, err)
	}
	media, err := l.SettledMedia(ctx)
	if err != nil || len(media) != 1 || len(media[0]) != 1 || jsonx.Text(media[0][0].Value("path")) != "/m/b.png" {
		t.Fatalf("SettledMedia() = %v, %v", media, err)
	}
	if _, err := l.UnheldMedia(ctx, []*jsonx.Object{jsonx.NewObject("sha256", da)}, 0, false, root); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("reference without path returned %v, want ErrPermanent", err)
	}
	if err := l.RecordRetiredMedia(ctx, []*jsonx.Object{refs[1], jsonx.NewObject("path", "/m/b.png", "sha256", "later")}); err != nil {
		t.Fatal(err)
	}
	candidates, err := l.RetiredCandidates(ctx, authority.CandidateMedia)
	key := sha256.Sum256([]byte("/m/b.png"))
	if err != nil || len(candidates) != 1 || candidates[0].Key != hex.EncodeToString(key[:]) ||
		jsonx.Text(candidates[0].Value.(*jsonx.Object).Value("sha256")) != db {
		t.Fatalf("RetiredCandidates() = %+v, %v", candidates, err)
	}
	if spill, err := l.RetiredCandidates(ctx, authority.CandidateSpillover); err != nil || len(spill) != 0 {
		t.Fatalf("RetiredCandidates(spillover) = %+v, %v", spill, err)
	}
	if err := l.DropRetiredCandidates(ctx, []string{candidates[0].Key}); err != nil {
		t.Fatal(err)
	}
	if left, err := l.RetiredCandidates(ctx, authority.CandidateMedia); err != nil || len(left) != 0 {
		t.Fatalf("RetiredCandidates() after drop = %+v, %v", left, err)
	}
}

// Stored results preserve compressed summaries, trim to current_turn_user_idx, retain distinct
// user rows, escape _stored values, and reject non-object results.
func TestLedgerResultKeepsOneTurnAndOneReply(t *testing.T) {
	t.Parallel()
	read := func(result any, payload string) *jsonx.Object {
		t.Helper()
		stored, err := ledgerResult(result, payload)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := loadResult(stored)
		if err != nil {
			t.Fatal(err)
		}
		return loaded
	}
	messages := func(result *jsonx.Object) []any {
		inner, _ := result.Value("result").(*jsonx.Object)
		list, _ := inner.Value("messages").([]any)
		return list
	}
	summarized := read(map[string]any{"_stored": "mine", "result": map[string]any{"_compressed": true, "messages": []any{
		map[string]any{"role": "user", "content": "old"}, map[string]any{"role": "assistant", "content": "a"}}}}, `{"text":"new"}`)
	if jsonx.Text(summarized.Value("_stored")) != "mine" || len(messages(summarized)) != 2 {
		t.Fatalf("summarized result = %s", jsonx.Text(summarized))
	}
	indexed := read(map[string]any{"result": map[string]any{"current_turn_user_idx": 1, "final_response": "b", "messages": []any{
		map[string]any{"role": "assistant", "content": "a"},
		map[string]any{"role": "user", "content": "asked", "api_content": "asked with context"},
		map[string]any{"role": "assistant", "content": "b"}}}}, `{"text":"something else"}`)
	inner, _ := indexed.Value("result").(*jsonx.Object)
	row, _ := inner.Value("_turn_user_row").(*jsonx.Object)
	if list := messages(indexed); len(list) != 1 || jsonx.Text(list[0].(*jsonx.Object).Value("content")) != "b" ||
		jsonx.Text(row.Value("api_content")) != "asked with context" {
		t.Fatalf("indexed result = %s", jsonx.Text(indexed))
	}
	if _, err := ledgerResult([]any{"not", "an", "object"}, `{}`); err == nil {
		t.Fatal("non-object result was stored")
	} else {
		refusedWith(t, err, fault.ReasonInvalidParams, "non-object result")
	}
	_, err := loadResult(`[1]`)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "stored non-object result")
}

// admDrainAfter returns a gate that allows the initial open reads and refuses later ones, plus the call counter.
func admDrainAfter(open int) (authority.Gate, *int) {
	reads := 0
	return func() *authority.GateRefusal {
		reads++
		if reads <= open {
			return nil
		}
		return &authority.GateRefusal{Reason: "runtime_draining", Field: "runtime", Detail: "draining"}
	}, &reads
}

// admConflict fails the test unless err is an admission_conflict refusal for a duplicate request ID.
func admConflict(t *testing.T, err error, what string) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != authority.AdmittedField || refusal.Detail != authority.AdmittedDetail {
		t.Fatalf("%s: got %v, want admission_conflict for duplicate request ID", what, err)
	}
}

// admRevision returns the session's runtime_revision.
func admRevision(t *testing.T, st *store, session string) int64 {
	t.Helper()
	return admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// admIDs returns comma-joined admission IDs in order, or an error string if the query failed.
func admIDs(rows []authority.Admission, err error) string {
	if err != nil {
		return "read failed: " + err.Error()
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return strings.Join(out, ",")
}

// Gates are evaluated in-transaction after queue cap on Admit (skipped on exact replay) and
// right after epoch check on Claim, writing nothing on refusal.
func TestLedgerClaimAnswersItsGateRightAfterTheEpoch(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	draining := func(err error, what string) {
		t.Helper()
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != "runtime_draining" || refusal.Field != "runtime" || refusal.Detail != "draining" {
			t.Fatalf("%s: got %v, want gate refusal with field and detail", what, err)
		}
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt("")); claimed != nil || moved || err != nil {
		t.Fatalf("empty queue claim = %+v, %v, %v", claimed, moved, err)
	}
	open, reads := admDrainAfter(1)
	in := admInput(epoch, session, "r0", "r0")
	in.Gate = open
	first := admAdmit(t, l, in, true)
	if *reads < 1 {
		t.Fatal("admission did not evaluate gate")
	}
	closed, _ := admDrainAfter(0)
	refused := admInput(epoch, session, "r1", "r1")
	refused.Gate = closed
	_, _, err := l.Admit(ctx, refused)
	draining(err, "gate-refused admission")
	replayGate, replayReads := admDrainAfter(0)
	in.Gate = replayGate
	if replay := admAdmit(t, l, in, false); replay.ID != first.ID || *replayReads != 0 {
		t.Fatalf("exact replay = %+v after %d gate evaluations", replay, *replayReads)
	}
	lost := authoritySession(t, st)
	stuck := admAdmit(t, l, admInput(epoch, lost, "s", "s"), true)
	if _, err := l.MarkUnknown(ctx, admClaim(t, l, epoch, lost, stuck.ID).Fence(), stuck.ID, nil); err != nil {
		t.Fatal(err)
	}
	gate := authority.GateRefusal{Reason: "runtime_draining", Field: "runtime", Detail: "draining"}.Gate()
	_, _, err = l.Claim(ctx, epoch+1, session, gate, authority.QueueHead{})
	staleEpoch(t, err, "gated claim under unheld epoch")
	for _, target := range []string{session, "absent", lost} {
		_, _, err := l.Claim(ctx, epoch, target, gate, authority.QueueHead{})
		draining(err, "gated claim on "+target)
	}
	if got := admStatus(t, st, first.ID); got != "queued:" {
		t.Fatalf("input status = %q after refused claims, want queued:", got)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 0 {
		t.Fatalf("session generation = %d after refused claims, want 0", generation)
	}
	_, _, err = l.Claim(ctx, epoch, "absent", nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonNotFound, "claim on missing session")
	for _, head := range []authority.QueueHead{authority.HeadAt(""), authority.HeadAt("someone-else")} {
		if claimed, moved, err := l.Claim(ctx, epoch, session, nil, head); claimed != nil || !moved || err != nil {
			t.Fatalf("claim with stale head %+v = %+v, %v, %v", head, claimed, moved, err)
		}
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "before the claim"})
	shut, _ := admDrainAfter(0)
	_, _, err = l.Claim(ctx, epoch, session, shut, authority.HeadAt(first.ID))
	draining(err, "claim with draining callable gate")
	opened, _ := admDrainAfter(1)
	claimed, moved, err := l.Claim(ctx, epoch, session, opened, authority.HeadAt(first.ID))
	mark := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	if err != nil || moved || claimed == nil || claimed.ID != first.ID || claimed.Status != authority.AdmissionStarted || claimed.Generation != 1 ||
		claimed.QueuedEpoch != epoch || mark == 0 || claimed.TranscriptMark != mark {
		t.Fatalf("head claim = %+v, %v, %v with mark %d", claimed, moved, err, mark)
	}
}

// ReturnClaim checks epoch then row, restores queued epoch and queue position, returns unstarted
// rows unchanged, and rejects stale tokens without modifying state.
func TestLedgerReturnClaimRefusesEveryStaleToken(t *testing.T) {
	t.Parallel()
	st, l, first, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(first, session, "a", "a"), true)
	b := admAdmit(t, l, admInput(first, session, "b", "b"), true)
	epoch := begunEpoch(t, st, "restarted")
	claimed := admClaim(t, l, epoch, session, a.ID)
	if claimed.QueuedEpoch != first || claimed.OwnerEpoch != epoch {
		t.Fatalf("claim = %+v, want queued epoch %d and owner epoch %d", claimed, first, epoch)
	}
	fence := claimed.Fence()
	revision := admRevision(t, st, session)
	_, err := l.ReturnClaim(ctx, authority.Fence{Epoch: first, Generation: fence.Generation}, a.ID, first)
	staleEpoch(t, err, "return under retired epoch")
	_, err = l.ReturnClaim(ctx, fence, "absent", first)
	refusedWith(t, err, fault.ReasonNotFound, "return of missing admission")
	_, err = l.ReturnClaim(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, a.ID, first)
	refusedWith(t, err, fault.ReasonStaleGeneration, "return under wrong generation")
	for range 2 {
		back, err := l.ReturnClaim(ctx, fence, a.ID, claimed.QueuedEpoch)
		if err != nil || back.Status != authority.AdmissionQueued || back.OwnerEpoch != first || back.Generation != 0 || back.Seq != a.Seq ||
			back.Attempts != 0 || !back.Started.IsZero() {
			t.Fatalf("ReturnClaim() = %+v, %v", back, err)
		}
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != int64(fence.Generation)-1 {
		t.Fatalf("session generation = %d after return", generation)
	}
	if after := admRevision(t, st, session); after != revision {
		t.Fatalf("ReturnClaim moved revision from %d to %d", revision, after)
	}
	if never, err := l.ReturnClaim(ctx, fence, b.ID, 0); err != nil || never.ID != b.ID || never.Status != authority.AdmissionQueued ||
		never.OwnerEpoch != first || never.Seq != b.Seq {
		t.Fatalf("ReturnClaim on unclaimed input = %+v, %v", never, err)
	}
	again := admClaim(t, l, epoch, session, a.ID)
	fence = again.Fence()
	stale := func(what string) {
		t.Helper()
		_, err := l.ReturnClaim(ctx, fence, a.ID, first)
		refusedWith(t, err, fault.ReasonStaleGeneration, what)
	}
	if _, _, err := l.Steer(ctx, fence, b.ID); err != nil {
		t.Fatal(err)
	}
	stale("return of claim with bound steering input")
	if moved, err := l.RevertSteer(ctx, fence, b.ID); err != nil || !moved {
		t.Fatalf("RevertSteer() = %v, %v", moved, err)
	}
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = runtime_generation + 1 WHERE id = ?`, session)
	stale("return of claim after session generation advanced")
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = runtime_generation - 1 WHERE id = ?`, session)
	if got := admStatus(t, st, a.ID); got != "started:" {
		t.Fatalf("claim status = %q after refused returns, want started:", got)
	}
	admSettle(t, l, again)
	stale("return of settled turn")
	later := admClaim(t, l, epoch, session, b.ID)
	next := begunEpoch(t, st, "again")
	_, err = l.ReturnClaim(ctx, authority.Fence{Epoch: next, Generation: later.Generation}, b.ID, first)
	refusedWith(t, err, fault.ReasonStaleGeneration, "return of unknown turn from retired epoch")
	if got := admStatus(t, st, b.ID); got != "unknown:" {
		t.Fatalf("retired epoch turn status = %q, want unknown:", got)
	}
}

// MarkUnknown increments session revision once per unknown transition, settles delivered steering
// transfers, and returns existing unknown or terminal statuses idempotently.
func TestLedgerMarkUnknownMovesTheRevisionOnce(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	c := admAdmit(t, l, admInput(epoch, session, "c", "c"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	if _, _, err := l.Steer(ctx, claimed.Fence(), b.ID); err != nil {
		t.Fatal(err)
	}
	revision := admRevision(t, st, session)
	_, err := l.MarkUnknown(ctx, authority.Fence{Epoch: epoch, Generation: claimed.Generation + 1}, a.ID, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "mark under wrong generation")
	_, err = l.MarkUnknown(ctx, claimed.Fence(), c.ID, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "mark of queued input")
	_, err = l.MarkUnknown(ctx, claimed.Fence(), "absent", nil)
	refusedWith(t, err, fault.ReasonNotFound, "mark of missing admission")
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, map[string]bool{b.ID: true}); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	if got := admStatus(t, st, b.ID); got != "terminal:interrupted" {
		t.Fatalf("delivered steering input status = %q, want terminal:interrupted", got)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("MarkUnknown moved revision from %d to %d", revision, after)
	}
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("repeated MarkUnknown = %s, %v", status, err)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("repeated MarkUnknown changed revision to %d", after)
	}
	if _, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	resolved := admRevision(t, st, session)
	if resolved != revision+2 {
		t.Fatalf("ResolveUnknown moved revision from %d to %d", revision+1, resolved)
	}
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil || status != authority.AdmissionTerminal {
		t.Fatalf("MarkUnknown on settled turn = %s, %v", status, err)
	}
	if after := admRevision(t, st, session); after != resolved {
		t.Fatalf("MarkUnknown on settled turn changed revision from %d to %d", resolved, after)
	}
}

// Settle is atomic across worker retirement, boundary writing, result storage, and steering
// decisions. Cancel is idempotent for terminal admissions and refuses running turns.
func TestLedgerSettleCommitsWholeOrNothing(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	prompt := "the opening prompt"
	a := admAdmit(t, l, admInput(epoch, session, "a", prompt), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	c := admAdmit(t, l, admInput(epoch, session, "c", "c"), true)
	_, err := l.Settle(ctx, authority.Fence{Epoch: epoch, Generation: 1}, a.ID, authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "Settle on unclaimed input")
	claimed := admClaim(t, l, epoch, session, a.ID)
	fence := claimed.Fence()
	for _, id := range []string{b.ID, c.ID} {
		if _, _, err := l.Steer(ctx, fence, id); err != nil {
			t.Fatal(err)
		}
	}
	fencedExec(t, st, `UPDATE admissions SET lineage_json = ? WHERE admission_id = ?`, `["`+session+`","`+other+`"]`, a.ID)
	for _, run := range [][2]string{{"turn-run", session}, {"tip-run", other}} {
		fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
			VALUES (?, ?, 'compute', ?, ?, 'registered', 'digest')`, run[0], run[1], int64(epoch), int64(fence.Generation))
	}
	revision := admRevision(t, st, session)
	_, err = l.Settle(ctx, authority.Fence{Epoch: epoch + 1, Generation: fence.Generation}, a.ID, authority.OutcomeCancelled, nil, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "cancelled outcome under stale epoch")
	_, err = l.Settle(ctx, fence, "absent", authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "Settle on missing admission")
	_, err = l.Settle(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, a.ID, authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "Settle under wrong generation")
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, map[string]any{"result": math.NaN()}, map[string]bool{b.ID: true},
		&authority.TurnBoundary{Notice: "Stopped."})
	refusedWith(t, err, fault.ReasonInvalidParams, "Settle with non-JSON result")
	executions := `SELECT group_concat(status, ',') FROM (SELECT status FROM worker_executions WHERE execution_id IN ('turn-run', 'tip-run')
		ORDER BY execution_id)`
	if got := fencedText(t, st, executions); got != "registered,registered" {
		t.Fatalf("worker statuses = %q after rolled-back Settle, want registered,registered", got)
	}
	if got := admStatus(t, st, a.ID) + " " + admStatus(t, st, b.ID); got != "started: terminal:steering" {
		t.Fatalf("admission statuses = %q after rolled-back Settle", got)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 || admRevision(t, st, session) != revision ||
		fencedText(t, st, `SELECT COALESCE(result_json, '') FROM admissions WHERE admission_id = ?`, a.ID) != "" {
		t.Fatalf("rolled-back Settle left %d messages, revision %d, or stored result", n, admRevision(t, st, session))
	}
	seq := fencedText(t, st, `SELECT seq FROM admissions WHERE admission_id = ?`, c.ID)
	messages := []any{
		map[string]any{"role": "user", "content": "[System: model changed]\n\n" + prompt},
		map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c1", "type": "function",
			"function": map[string]any{"name": "t", "arguments": "{}"}}}},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "out"},
		map[string]any{"role": "user", "content": "follow up", "display_kind": "steer"},
		map[string]any{"role": "assistant", "content": "done"},
	}
	result := map[string]any{"result": map[string]any{"final_response": "done", "messages": messages}}
	settled, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, result, map[string]bool{b.ID: true, c.ID: false}, nil)
	if err != nil || settled.Status != authority.AdmissionTerminal || settled.Outcome != authority.OutcomeCompleted {
		t.Fatalf("retried Settle() = %+v, %v", settled, err)
	}
	if got := fencedText(t, st, executions); got != "terminal,terminal" {
		t.Fatalf("worker statuses = %q after Settle, want terminal,terminal", got)
	}
	row := `SELECT status || ':' || COALESCE(outcome, '') || ':' || COALESCE(generation, '') || ':' || (settled_at IS NULL) || ':' || seq
		FROM admissions WHERE admission_id = ?`
	if got := fencedText(t, st, row, b.ID); !strings.HasPrefix(got, "terminal:steered:"+strconv.FormatInt(int64(fence.Generation), 10)+":0:") {
		t.Fatalf("delivered steering input = %q", got)
	}
	if got := fencedText(t, st, row, c.ID); got != "queued:::1:"+seq {
		t.Fatalf("undelivered steering input = %q", got)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("Settle moved revision from %d to %d", revision, after)
	}
	found, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	inner, _ := found.Result.Value("result").(*jsonx.Object)
	kept, _ := inner.Value("messages").([]any)
	var roles []string
	for _, message := range kept {
		roles = append(roles, roleOf(message))
	}
	if !slices.Equal(roles, []string{"assistant", "tool", "user", "assistant"}) {
		t.Fatalf("stored result roles = %v", roles)
	}
	if again, err := l.Cancel(ctx, epoch, a.ID); err != nil || again.Status != authority.AdmissionTerminal || again.Outcome != authority.OutcomeCompleted {
		t.Fatalf("Cancel on settled input = %+v, %v", again, err)
	}
	_, err = l.Cancel(ctx, epoch, "absent")
	refusedWith(t, err, fault.ReasonNotFound, "Cancel on missing admission")
	next := admClaim(t, l, epoch, session, c.ID)
	if next.Generation != fence.Generation+1 {
		t.Fatalf("next claim generation = %d after %d", next.Generation, fence.Generation)
	}
	_, err = l.Cancel(ctx, epoch, c.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "Cancel on running turn")
}

// ResolveUnknown refuses non-unknown rows, commits same-epoch captured results with the hedged
// boundary, and ignores foreign-epoch captures while writing the caller's notice.
func TestLedgerResolveUnknownCommitsOnlyItsOwnCapture(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	_, err := l.ResolveUnknown(ctx, epoch, a.ID, 1, "", nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "ResolveUnknown on queued input")
	claimed := admClaim(t, l, epoch, session, a.ID)
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "lost"})
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil {
		t.Fatal(err)
	}
	_, err = l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeRejected,
		Result: map[string]any{}})
	refusedWith(t, err, fault.ReasonInvalidParams, "invalid captured outcome")
	captured := &authority.CapturedResult{Outcome: authority.OutcomeCompleted, Result: map[string]any{"result": map[string]any{"final_response": "saved"}}}
	for range 2 {
		resolved, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "ignored", captured)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeCompleted {
			t.Fatalf("captured ResolveUnknown = %+v, %v", resolved, err)
		}
	}
	found, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); jsonx.Text(inner.Value("final_response")) != "saved" {
		t.Fatalf("captured result = %s", jsonx.Text(found.Result))
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("transcript tail = %q after captured resolution", tail)
	}
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	second := admClaim(t, l, epoch, session, b.ID)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('lost-turn', ?, 'compute', ?, ?, 'registered', 'digest')`, session, int64(epoch), int64(second.Generation))
	next := begunEpoch(t, st, "next")
	execution := `SELECT status FROM worker_executions WHERE execution_id = 'lost-turn'`
	if got := fencedText(t, st, execution); got != "unknown" {
		t.Fatalf("lost turn execution status = %q after epoch retirement, want unknown", got)
	}
	notice := "An automated delivery was interrupted."
	resolved, err := l.ResolveUnknown(ctx, next, b.ID, second.Generation, notice, &authority.CapturedResult{Outcome: authority.OutcomeCompleted,
		Result: map[string]any{"result": map[string]any{}}})
	if err != nil || resolved.Outcome != authority.OutcomeInterrupted {
		t.Fatalf("foreign-epoch ResolveUnknown = %+v, %v", resolved, err)
	}
	if got, err := l.SettledResult(ctx, b.ID, nil); err != nil || got != nil {
		t.Fatalf("foreign-epoch capture persisted: %+v, %v", got, err)
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+notice {
		t.Fatalf("transcript tail = %q after foreign-epoch resolution", tail)
	}
	if got := fencedText(t, st, execution); got != "terminal" {
		t.Fatalf("resolved turn execution status = %q, want terminal", got)
	}
}

// ledgerChain rejects missing sessions, cycles, and chains exceeding ledgerChainCap.
func TestLedgerChainRefusesALoopAndAnOverlongLine(t *testing.T) {
	t.Parallel()
	st, _, _, _ := admOpen(t)
	ctx := t.Context()
	continued := func(parent, child string) {
		t.Helper()
		fencedExec(t, st, `UPDATE sessions SET end_reason = 'compression', ended_at = 1 WHERE id = ?`, parent)
		fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, parent, child)
	}
	db := readDB(t, st)
	_, err := ledgerChain(ctx, db, "absent")
	refusedWith(t, err, fault.ReasonNotFound, "missing session chain")
	a, b := authoritySession(t, st), authoritySession(t, st)
	continued(a, b)
	continued(b, a)
	_, err = ledgerChain(ctx, db, a)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "cyclic compression chain")
	line := []string{authoritySession(t, st)}
	for range ledgerChainCap - 1 {
		next := authoritySession(t, st)
		continued(line[len(line)-1], next)
		line = append(line, next)
	}
	if chain, err := ledgerChain(ctx, db, line[0]); err != nil || !slices.Equal(chain, line) {
		t.Fatalf("chain of %d sessions returned %d sessions, %v", len(line), len(chain), err)
	}
	continued(line[len(line)-1], authoritySession(t, st))
	_, err = ledgerChain(ctx, db, line[0])
	refusedWith(t, err, fault.ReasonAdmissionConflict, "overlong compression chain")
}

// Recover counts only marked admissions, while orphaned running workers transition to unknown with count 0.
func TestLedgerRecoverCountsOnlyInputs(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	fencedExec(t, st, `INSERT INTO runtime_epochs (holder, instance, began_at, retired_at) VALUES ('gone-process', 'old', 1, 2)`)
	old := admNumber(t, st, `SELECT epoch FROM runtime_epochs WHERE holder = 'gone-process'`)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('orphan', ?, 'compute', ?, 0, 'running', 'digest')`, session, old)
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 0 {
		t.Fatalf("Recover() = %d, %v", marked, err)
	}
	if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = 'orphan'`); got != "unknown" {
		t.Fatalf("retired-epoch execution status = %q, want unknown", got)
	}
	admAdmit(t, l, admInput(epoch, session, "r1", "r1"), true)
	_, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "claim behind unknown execution")
}

// SettledResult checks epoch, row existence, and owner fence, returning detached results for live and retired rows.
func TestLedgerSettledResultFencesTheEpochThenTheRowThenTheOwner(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	fence := claimed.Fence()
	for _, id := range []string{a.ID, "missing"} {
		_, err := l.SettledResult(ctx, id, &authority.Fence{Epoch: epoch + 7, Generation: fence.Generation})
		staleEpoch(t, err, "SettledResult under unheld epoch")
	}
	for _, owner := range []*authority.Fence{nil, &fence} {
		_, err := l.SettledResult(ctx, "missing", owner)
		refusedWith(t, err, fault.ReasonNotFound, "SettledResult on missing admission")
	}
	if running, err := l.SettledResult(ctx, a.ID, &fence); err != nil || running == nil || running.Result != nil ||
		running.Admission.Status != authority.AdmissionStarted {
		t.Fatalf("owner SettledResult on running turn = %+v, %v", running, err)
	}
	if running, err := l.SettledResult(ctx, a.ID, nil); err != nil || running != nil {
		t.Fatalf("SettledResult on running turn = %+v, %v", running, err)
	}
	if _, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, map[string]any{"result": map[string]any{"final_response": "done"}},
		nil, nil); err != nil {
		t.Fatal(err)
	}
	found, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || found == nil || found.Admission.ID != a.ID || found.Admission.Status != authority.AdmissionTerminal || found.Result.Len() != 1 {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	inner, _ := found.Result.Value("result").(*jsonx.Object)
	if jsonx.Text(inner.Value("final_response")) != "done" || inner.Len() != 1 {
		t.Fatalf("settled result = %s", jsonx.Text(found.Result))
	}
	inner.Set("final_response", "mutated")
	again, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || again == nil || jsonx.Text(again.Result.Value("result").(*jsonx.Object).Value("final_response")) != "done" {
		t.Fatalf("mutating returned result affected store: %+v, %v", again, err)
	}
	c := admAdmit(t, l, admInput(epoch, session, "c", "c"), true)
	if _, err := l.Cancel(ctx, epoch, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := l.SettledResult(ctx, c.ID, nil); err != nil || got != nil {
		t.Fatalf("SettledResult on cancelled input = %+v, %v", got, err)
	}
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('gone-1', 99, 'idem', 'local:p', 'deleted', 'd', 'queue', 'completed', ?, 3,
		'{"answer":42}', 60)`, int64(epoch))
	for _, owner := range []*authority.Fence{nil, {Epoch: epoch, Generation: 3}} {
		got, err := l.SettledResult(ctx, "gone-1", owner)
		if err != nil || got == nil || got.Admission.Seq != 99 || got.Admission.Status != authority.AdmissionTerminal || got.Admission.Retired.IsZero() ||
			!jsonx.Equal(got.Result.Value("answer"), 42) {
			t.Fatalf("SettledResult on retired row = %+v, %v", got, err)
		}
	}
	newer := begunEpoch(t, st, "newer")
	_, err = l.SettledResult(ctx, a.ID, &authority.Fence{Epoch: newer, Generation: fence.Generation})
	refusedWith(t, err, fault.ReasonStaleGeneration, "owner SettledResult from earlier epoch")
}

// Admit validates inputs before consulting the store, failing with invalid_params even under a stale epoch.
func TestLedgerAdmitChecksItsInputBeforeTheStore(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	for what, change := range map[string]func(in *authority.Input){
		"empty principal":          func(in *authority.Input) { in.Principal = "" },
		"1025-character principal": func(in *authority.Input) { in.Principal = authority.Principal(strings.Repeat("p", 1025)) },
		"empty session id":         func(in *authority.Input) { in.Session = "" },
		"empty request id":         func(in *authority.Input) { in.Request = "" },
		"list payload":             func(in *authority.Input) { in.Payload = []any{} },
		"NaN in payload":           func(in *authority.Input) { in.Payload = map[string]any{"bad": math.NaN()} },
		"unrecognized intent":      func(in *authority.Input) { in.Intent = "later" },
	} {
		for _, at := range []authority.Epoch{epoch, epoch + 1} {
			in := admInput(at, session, "fresh", "x")
			change(&in)
			_, _, err := l.Admit(ctx, in)
			refusedWith(t, err, fault.ReasonInvalidParams, what)
		}
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("refused inputs left %d rows, want 0", n)
	}
	for _, intent := range authority.Intents() {
		in := admInput(epoch, session, "intent-"+string(intent), "x")
		in.Intent = intent
		if row := admAdmit(t, l, in, true); row.Intent != intent {
			t.Fatalf("admitted intent = %s, want %s", row.Intent, intent)
		}
	}
}

// Retired sessions answer exact retries from tombstones, fail conflicting payloads, reject unseen
// request IDs with not_found, and remain visible to Get while hidden from Find and Match.
func TestLedgerAnswersARetiredSessionFromItsTombstones(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	in := admInput(epoch, session, "r1", "r1")
	if got, err := l.RetiredReplay(ctx, in); got != nil || err != nil {
		t.Fatalf("RetiredReplay on live session = %+v, %v", got, err)
	}
	a := admAdmit(t, l, in, true)
	changed := in
	changed.Payload = map[string]any{"text": "changed"}
	_, _, err := l.Admit(ctx, changed)
	admConflict(t, err, "conflicting payload on live input")
	admSettle(t, l, admClaim(t, l, epoch, session, a.ID))
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) SELECT admission_id, seq, request_id, principal_id, session_id, payload_digest, intent,
		outcome, owner_epoch, generation, result_json, 60 FROM admissions WHERE session_id = ?`, session)
	fencedExec(t, st, `DELETE FROM admissions WHERE session_id = ?`, session)
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES (?, 50)`, session)
	count := admNumber(t, st, `SELECT COUNT(*) FROM admissions`)
	replayed, created, err := l.Admit(ctx, in)
	if err != nil || created || replayed.ID != a.ID || replayed.Seq != a.Seq || replayed.Status != authority.AdmissionTerminal ||
		replayed.Outcome != authority.OutcomeCompleted || replayed.Payload.Len() != 0 || replayed.Retired.IsZero() {
		t.Fatalf("retry on retired session = %+v, %v, %v", replayed, created, err)
	}
	if got, err := l.RetiredReplay(ctx, in); err != nil || got == nil || got.ID != a.ID {
		t.Fatalf("RetiredReplay() = %+v, %v", got, err)
	}
	_, _, err = l.Admit(ctx, changed)
	admConflict(t, err, "conflicting payload on retired input")
	_, err = l.RetiredReplay(ctx, changed)
	admConflict(t, err, "RetiredReplay with conflicting payload")
	fresh := in
	fresh.Request = "fresh"
	_, _, err = l.Admit(ctx, fresh)
	refusedWith(t, err, fault.ReasonNotFound, "new request ID on retired session")
	_, err = l.RetiredReplay(ctx, fresh)
	refusedWith(t, err, fault.ReasonNotFound, "RetiredReplay for unseen request ID")
	stale := in
	stale.Epoch = epoch + 1
	_, err = l.RetiredReplay(ctx, stale)
	staleEpoch(t, err, "RetiredReplay under unheld epoch")
	nobody := in
	nobody.Principal = ""
	_, err = l.RetiredReplay(ctx, nobody)
	refusedWith(t, err, fault.ReasonInvalidParams, "RetiredReplay without principal")
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != count {
		t.Fatalf("retired-session reads wrote %d rows", n-count)
	}
	if found, err := l.Find(ctx, in.Principal, session, "r1"); err != nil || found != nil {
		t.Fatalf("Find(retired) = %+v, %v", found, err)
	}
	request := "r1"
	if got := admIDs(l.Match(ctx, authority.AdmissionFilter{Request: &request})); got != "" {
		t.Fatalf("live Match found %q", got)
	}
	if got, err := l.Get(ctx, a.ID); err != nil || got == nil || got.Seq != a.Seq || got.Status != authority.AdmissionTerminal ||
		got.Outcome != authority.OutcomeCompleted || got.Payload.Len() != 0 {
		t.Fatalf("Get(retired) = %+v, %v", got, err)
	}
	other := authoritySession(t, st)
	if later := admAdmit(t, l, admInput(epoch, other, "r2", "r2"), true); later.Seq <= a.Seq {
		t.Fatalf("later input seq = %d after retired %d", later.Seq, a.Seq)
	}
}

// Gate checks run before all admission extras and write nothing on refusal.
func TestLedgerGateComesBeforeEveryExtra(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	started := admAdmit(t, l, admInput(epoch, session, "r1", "r1"), true)
	admClaim(t, l, epoch, session, started.ID)
	spent := admInput(epoch, other, "api-req", "a")
	spent.Principal = authority.PrincipalAPI.With("key")
	admAdmit(t, l, spent, true)
	gate := authority.GateRefusal{Reason: "runtime_draining"}.Gate()
	count := admNumber(t, st, `SELECT COUNT(*) FROM admissions`)
	for _, c := range []struct {
		what, reason string
		extra        func(in *authority.Input)
	}{
		{"replacement of started input", fault.ReasonAdmissionStarted, func(in *authority.Input) { in.Replaces = started.ID }},
		{"supersede of missing input", fault.ReasonStaleGeneration, func(in *authority.Input) { in.Supersedes = "absent" }},
		{"API request ID spent by another session", fault.ReasonAdmissionConflict, func(in *authority.Input) {
			in.Request = "api-req"
			in.Target = &authority.APITarget{Settings: map[string]any{}, ClientKey: true}
		}},
	} {
		for _, gated := range []bool{true, false} {
			in := admInput(epoch, session, "fresh", "fresh")
			in.Principal = authority.PrincipalAPI.With("key")
			c.extra(&in)
			want := c.reason
			if gated {
				in.Gate, want = gate, "runtime_draining"
			}
			_, _, err := l.Admit(ctx, in)
			refusedWith(t, err, want, c.what)
		}
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != count {
		t.Fatalf("refused inputs wrote %d rows", n-count)
	}
	if got := admStatus(t, st, started.ID); got != "started:" {
		t.Fatalf("started input status = %q after refusals, want started:", got)
	}
}

// Self-rehoming increments the session revision and preserves exact retries. HasPending distinguishes
// nil statuses (any status) from empty slices (no match).
func TestLedgerRehomesOntoItsOwnSessionAndReadsEmptyStatuses(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	moved, err := l.RehomeQueued(ctx, epoch, session, session, authority.PrincipalLocal.Prefix())
	if err != nil || !slices.Equal(moved, []string{a.ID, b.ID}) {
		t.Fatalf("RehomeQueued() = %v, %v", moved, err)
	}
	if revision := admRevision(t, st, session); revision != 2 {
		t.Fatalf("self-rehome revision = %d, want 2", revision)
	}
	if replay := admAdmit(t, l, admInput(epoch, session, "a", "a"), false); replay.ID != a.ID || replay.Seq != a.Seq {
		t.Fatalf("retry after rehome = %+v", replay)
	}
	for _, check := range []struct {
		sessions []string
		statuses []authority.AdmissionStatus
		want     bool
	}{
		{nil, nil, true},
		{[]string{session}, nil, true},
		{nil, []authority.AdmissionStatus{}, false},
		{[]string{session}, []authority.AdmissionStatus{}, false},
		{[]string{session, "absent"}, []authority.AdmissionStatus{authority.AdmissionQueued}, true},
		{[]string{"absent"}, nil, false},
	} {
		if got, err := l.HasPending(ctx, check.sessions, check.statuses); err != nil || got != check.want {
			t.Fatalf("HasPending(%v, %#v) = %v, %v, want %v", check.sessions, check.statuses, got, err, check.want)
		}
	}
}

// Match filters in sequence order, List returns empty for missing sessions, and Latest returns
// the newest row in the session containing the top-level payload marker.
func TestLedgerMatchesAndFindsTheNewestMarkedInput(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	first := admAdmit(t, l, admInput(epoch, session, "run-1", "x"), true)
	second := admAdmit(t, l, admInput(epoch, other, "run-1", "x"), true)
	thirdIn := admInput(epoch, session, "run-2", "x")
	thirdIn.Principal = "local:b"
	third := admAdmit(t, l, thirdIn, true)
	if _, err := l.Cancel(ctx, epoch, second.ID); err != nil {
		t.Fatal(err)
	}
	sender, b, nobody, run := authority.Principal("local:p"), authority.Principal("local:b"), authority.Principal("nobody"), "run-1"
	for _, check := range []struct {
		filter authority.AdmissionFilter
		want   string
	}{
		{authority.AdmissionFilter{Principal: &sender, Request: &run}, first.ID + "," + second.ID},
		{authority.AdmissionFilter{Session: &session, Request: &run}, first.ID},
		{authority.AdmissionFilter{Admission: &third.ID, Principal: &b}, third.ID},
		{authority.AdmissionFilter{Principal: &nobody}, ""},
	} {
		if got := admIDs(l.Match(ctx, check.filter)); got != check.want {
			t.Fatalf("Match(%+v) = %q, want %q", check.filter, got, check.want)
		}
	}
	if got := admIDs(l.List(ctx, "absent", false)); got != "" {
		t.Fatalf("List(absent) = %q, want empty", got)
	}
	tip := authoritySession(t, st)
	marked := func(target, request, text string) authority.Input {
		in := admInput(epoch, target, request, text)
		in.Payload = map[string]any{"native_text_v1": map[string]any{"text": text}}
		return in
	}
	latest := func(target, marker, want string) {
		t.Helper()
		got, err := l.Latest(ctx, target, marker)
		if err != nil || (want == "") != (got == nil) || got != nil && got.ID != want {
			t.Fatalf("Latest(%s) = %+v, %v, want %q", marker, got, err, want)
		}
	}
	latest(tip, "native_text_v1", "")
	nestedIn := admInput(epoch, tip, "nested", "deep")
	nestedIn.Payload = map[string]any{"wrapper": map[string]any{"native_text_v1": map[string]any{"text": "deep"}}}
	nested := admAdmit(t, l, nestedIn, true)
	latest(tip, "native_text_v1", "")
	if _, err := l.Cancel(ctx, epoch, nested.ID); err != nil {
		t.Fatal(err)
	}
	settled := admAdmit(t, l, marked(tip, "settled", "one"), true)
	admSettle(t, l, admClaim(t, l, epoch, tip, settled.ID))
	started := admAdmit(t, l, marked(tip, "started", "two"), true)
	claimed := admClaim(t, l, epoch, tip, started.ID)
	latest(tip, "native_text_v1", started.ID)
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), started.ID, nil); err != nil {
		t.Fatal(err)
	}
	plain := admAdmit(t, l, admInput(epoch, tip, "plain-1", "plain"), true)
	admAdmit(t, l, marked(other, "elsewhere", "other"), true)
	latest(tip, "native_text_v1", started.ID)
	queued := admAdmit(t, l, marked(tip, "queued", "three"), true)
	latest(tip, "native_text_v1", queued.ID)
	if _, err := l.ResolveUnknown(ctx, epoch, started.ID, claimed.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Cancel(ctx, epoch, queued.ID); err != nil {
		t.Fatal(err)
	}
	latest(tip, "native_text_v1", queued.ID)
	latest(tip, "text", plain.ID)
	latest("absent", "native_text_v1", "")
}

// Separate store files maintain independent epochs, admissions, and queue states.
func TestLedgerKeepsEachStoreApart(t *testing.T) {
	t.Parallel()
	here, l, epoch, session := admOpen(t)
	ctx := t.Context()
	there, _ := openTestStore(t, t.TempDir())
	elsewhere := ledger{there}
	away := authoritySession(t, there)
	_, _, err := elsewhere.Admit(ctx, admInput(epoch, away, "r1", "x"))
	staleEpoch(t, err, "admission under epoch from another store")
	theirs := begunEpoch(t, there, "there")
	mine := admAdmit(t, l, admInput(epoch, session, "r1", "x"), true)
	row := admAdmit(t, elsewhere, admInput(theirs, away, "r1", "x"), true)
	if got, err := elsewhere.Get(ctx, mine.ID); err != nil || got != nil && got.ID != row.ID {
		t.Fatalf("other store Get(mine.ID) = %+v, %v", got, err)
	}
	admClaim(t, elsewhere, theirs, away, row.ID)
	if got := admStatus(t, here, mine.ID); got != "queued:" {
		t.Fatalf("local input status = %q after claim in other store, want queued:", got)
	}
}

// Ledger rows, results, retries, conflicts, and queued items persist across process restarts.
func TestLedgerKeepsItsLifecycleForTheNextProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	gone, goneSelf := openTestStore(t, dir)
	st, _ := openTestStore(t, dir)
	dead := begunEpoch(t, gone, "gone")
	session := authoritySession(t, gone)
	before := ledger{gone}
	a := admAdmit(t, before, admInput(dead, session, "r1", "x"), true)
	b := admAdmit(t, before, admInput(dead, session, "r2", "y"), true)
	claimed := admClaim(t, before, dead, session, a.ID)
	settled, err := before.Settle(ctx, claimed.Fence(), a.ID, authority.OutcomeCompleted, map[string]any{"answer": 42}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := goneSelf.Close(); err != nil {
		t.Fatal(err)
	}
	epoch := begunEpoch(t, st, "next")
	l := ledger{st}
	if got, err := l.Get(ctx, a.ID); err != nil || got == nil || got.Seq != settled.Seq || got.Status != settled.Status || got.Outcome != settled.Outcome ||
		got.Generation != settled.Generation || got.OwnerEpoch != dead || !got.Settled.Equal(settled.Settled) {
		t.Fatalf("settled input after restart = %+v, %v, want %+v", got, err, settled)
	}
	if replay := admAdmit(t, l, admInput(epoch, session, "r1", "x"), false); replay.ID != a.ID || replay.Status != authority.AdmissionTerminal {
		t.Fatalf("retry after restart = %+v", replay)
	}
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r1", "changed"))
	admConflict(t, err, "conflicting payload after restart")
	if got := admIDs(l.List(ctx, session, true)); got != b.ID {
		t.Fatalf("pending queue after restart = %q, want %s", got, b.ID)
	}
	if next := admClaim(t, l, epoch, session, b.ID); next.Generation != claimed.Generation+1 {
		t.Fatalf("next claim generation = %d after %d", next.Generation, claimed.Generation)
	}
	if found, err := l.SettledResult(ctx, a.ID, nil); err != nil || found == nil || !jsonx.Equal(found.Result.Value("answer"), 42) {
		t.Fatalf("SettledResult after restart = %+v, %v", found, err)
	}
}

// Result lists normalize key-value pairs using Python dict() rules and reject malformed inputs with invalid_params.
func TestLedgerResultReadsAListTheWayDictDoes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		result any
		want   string
	}{
		{[]any{}, `{}`},
		{[]any{[]any{"b", 1}, []any{"a", 2}, []any{"b", 3}}, `{"a":2,"b":3}`},
		{[]any{"ab"}, `{"a":"b"}`},
		{[]any{map[string]any{"x": 1, "y": 2}}, `{"x":"y"}`},
		{[]any{[]any{1, "one"}, []any{true, "first"}, []any{2.5, "half"}}, `{"1":"first","2.5":"half"}`},
		{[]any{[]any{nil, "missing"}}, `{"null":"missing"}`},
		{[]any{"\xed\xa0\xbd\xed\xb8\x80"}, "{\"�\":\"�\"}"},
		{map[string]any{"text": "finished"}, `{"text":"finished"}`},
	} {
		stored, err := ledgerResult(c.result, `{}`)
		if err != nil || stored != c.want {
			t.Fatalf("ledgerResult(%#v) = %s, %v, want %s", c.result, stored, err, c.want)
		}
	}
	for _, bad := range []any{[]any{[]any{"a"}}, []any{"abc"}, []any{1}, []any{[]any{[]any{}, 1}}, []any{[]any{map[string]any{}, 1}},
		[]any{[]any{"a", 1}, []any{1, 2}}, []any{[]any{nil, 1}, []any{2, 3}}, "text", 5} {
		_, err := ledgerResult(bad, `{}`)
		refusedWith(t, err, fault.ReasonInvalidParams, fmt.Sprintf("result %#v", bad))
	}
}

// imageBytes decodes padded base64 images cleanly while compactAPIPayload preserves text keys
// and Responses API history.
func TestLedgerReadsInlineImagesTheWayUpstreamDoes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		url  string
		want string
		ok   bool
	}{
		{"data:image/png;base64,QQ==", "A", true},
		{"data:image/png;base64,QR==", "A", true},
		{"DATA:Image/PNG;charset=x;BASE64,QUJD", "ABC", true},
		{"data:image/webp;base64,", "", true},
		{"data:image/png;base64,QQ", "", false},
		{"data:image/png;base64,QQ=", "", false},
		{"data:image/png;base64,QQ==QQ==", "", false},
		{"data:image/png;base64,QU\nJD", "", false},
		{"data:image/png;base64,QU JD", "", false},
		{"data:image/svg+xml;base64,QUJD", "", false},
		{"data:image/png,QUJD", "", false},
		{"https://example.com/a.png", "", false},
	} {
		data, ok := imageBytes(c.url)
		if ok != c.ok || string(data) != c.want {
			t.Fatalf("imageBytes(%q) = %q, %v, want %q, %v", c.url, data, ok, c.want, c.ok)
		}
	}
	history := func() *jsonx.Object { return jsonx.NewObject("history", []any{"earlier"}) }
	untexted := compactAPIPayload(jsonx.NewObject("api_turn_v1", history()), "chat:1")
	if text, held := untexted.Get("text"); !held || text != nil {
		t.Fatalf("compacted untexted payload text = %v, %v, want nil, true", text, held)
	}
	if kept, held := untexted.Value("api_turn_v1").(*jsonx.Object).Get("history"); !held || kept != nil {
		t.Fatalf("compacted payload history = %v, %v, want nil, true", kept, held)
	}
	texted := compactAPIPayload(jsonx.NewObject("text", "plain", "api_turn_v1", history()), "chat:2")
	if text := texted.Value("text"); text != "plain" {
		t.Fatalf("compacted payload text = %v, want plain", text)
	}
	if kept := compactAPIPayload(jsonx.NewObject("api_turn_v1", history()), "responses:1"); kept != nil {
		t.Fatalf("Responses payload unexpectedly compacted: %v", kept)
	}
}

// Beginning a new epoch marks started turns from closed epochs unknown, blocking new claims
// and rejecting stale-epoch settlements while allowing other queued cancellations.
func TestLedgerFencesTheTurnOfAnEndedProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	gone, goneSelf := openTestStore(t, dir)
	st, _ := openTestStore(t, dir)
	dead := begunEpoch(t, gone, "boot")
	session := authoritySession(t, gone)
	before := ledger{gone}
	first := admAdmit(t, before, admInput(dead, session, "one", "hello"), true)
	second := admAdmit(t, before, admInput(dead, session, "two", "hello"), true)
	elsewhere := admInput(dead, session, "one", "hello")
	elsewhere.Principal = "local:other"
	third := admAdmit(t, before, elsewhere, true)
	if first.Seq >= second.Seq || second.Seq >= third.Seq {
		t.Fatalf("the inputs took the sequence numbers %d, %d and %d", first.Seq, second.Seq, third.Seq)
	}
	admSettle(t, before, admClaim(t, before, dead, session, first.ID))
	running := admClaim(t, before, dead, session, second.ID)
	if err := goneSelf.Close(); err != nil {
		t.Fatal(err)
	}
	epoch := begunEpoch(t, st, "replacement")
	if epoch <= dead {
		t.Fatalf("replacement epoch = %d after %d", epoch, dead)
	}
	l := ledger{st}
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 0 {
		t.Fatalf("Recover() after takeover = %d, %v", marked, err)
	}
	if got := admStatus(t, st, second.ID); got != "unknown:" {
		t.Fatalf("closed-process turn status = %q, want unknown:", got)
	}
	_, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "claim behind closed-process turn")
	_, err = l.Settle(ctx, running.Fence(), second.ID, authority.OutcomeCompleted, nil, nil, nil)
	staleEpoch(t, err, "settlement under closed-process epoch")
	if cancelled, err := l.Cancel(ctx, epoch, third.ID); err != nil || cancelled.Outcome != authority.OutcomeCancelled {
		t.Fatalf("Cancel() of queued input = %+v, %v", cancelled, err)
	}
	if got := admIDs(l.List(ctx, session, true)); got != second.ID {
		t.Fatalf("pending inputs = %q, want %s", got, second.ID)
	}
}

// SQLite errors during Admit or Claim roll back atomically without partial state changes.
func TestLedgerSQLiteFailureLeavesNothingAcknowledged(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	in := admInput(epoch, session, "one", "hello")
	fencedExec(t, st, `CREATE TRIGGER refuse_admission BEFORE INSERT ON admissions BEGIN SELECT RAISE(ABORT, 'admission fixture'); END`)
	if _, _, err := l.Admit(ctx, in); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("failed insert Admit() = %v, want ErrPermanent", err)
	}
	if got := admIDs(l.List(ctx, session, false)); got != "" {
		t.Fatalf("failed Admit left rows %q", got)
	}
	fencedExec(t, st, `DROP TRIGGER refuse_admission`)
	row := admAdmit(t, l, in, true)
	fencedExec(t, st, `CREATE TRIGGER refuse_claim BEFORE UPDATE ON admissions BEGIN SELECT RAISE(ABORT, 'claim fixture'); END`)
	if _, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("failed update Claim() = %v, want ErrPermanent", err)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 0 {
		t.Fatalf("failed Claim changed session generation to %d", generation)
	}
	if got := admStatus(t, st, row.ID); got != "queued:" {
		t.Fatalf("failed Claim left input status %q, want queued:", got)
	}
	fencedExec(t, st, `DROP TRIGGER refuse_claim`)
	if claimed := admClaim(t, l, epoch, session, row.ID); claimed.Generation != 1 {
		t.Fatalf("post-failure Claim generation = %d, want 1", claimed.Generation)
	}
}

// Lone surrogates in payloads are stored as escaped valid UTF-8, combine surrogate pairs into
// single code points, and survive rehome and API payload compaction.
func TestLedgerKeepsALoneSurrogateThroughRehomeAndCompaction(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	lone := "truncated byte \xed\xb3\x83, explicit pair "
	split, joined := lone+"\xed\xa0\xbc\xed\xbe\xae", lone+"\xf0\x9f\x8e\xae"
	in := admInput(epoch, session, "surrogate", split)
	first := admAdmit(t, l, in, true)
	if moved, err := l.RehomeQueued(ctx, epoch, session, other, "local:"); err != nil || !slices.Equal(moved, []string{first.ID}) {
		t.Fatalf("RehomeQueued() = %v, %v", moved, err)
	}
	in.Session = other
	for _, again := range []authority.Input{in, admInput(epoch, other, "surrogate", joined)} {
		if replay := admAdmit(t, l, again, false); replay.ID != first.ID {
			t.Fatalf("retry on new session = %+v, want row %s", replay, first.ID)
		}
	}
	_, _, err := l.Admit(ctx, admInput(epoch, other, "surrogate", "truncated byte \xef\xbf\xbd, explicit pair \xf0\x9f\x8e\xae"))
	admConflict(t, err, "replacement character instead of lone surrogate")
	raw := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, first.ID)
	if stored, err := storedPayload(raw); !utf8.ValidString(raw) || err != nil || stored.Value("text") != joined {
		t.Fatalf("stored payload = %q, want valid UTF-8 decoding to %q", raw, joined)
	}
	api := authoritySession(t, st)
	chat := admInput(epoch, api, "req", "")
	chat.Principal = "api:key"
	chat.Payload = map[string]any{"text": split, "api_turn_v1": map[string]any{"media": []any{},
		"history": []any{map[string]any{"role": "user", "content": "x"}}}}
	row := admAdmit(t, l, chat, true)
	admSettle(t, l, admClaim(t, l, epoch, api, row.ID))
	if n, err := l.CompactAPIPayloads(ctx, []string{row.ID}); err != nil || n != 1 {
		t.Fatalf("CompactAPIPayloads() = %d, %v", n, err)
	}
	compacted, err := storedPayload(fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, row.ID))
	data, _ := compacted.Value("api_turn_v1").(*jsonx.Object)
	history, held := data.Get("history")
	if err != nil || compacted.Value("text") != joined || !held || history != nil {
		t.Fatalf("compacted payload = %v, %v, want text %q and null history", compacted, err, joined)
	}
}

// Settled and captured results combine valid surrogate pairs and replace only unpaired surrogates with U+FFFD.
func TestLedgerStoresResultsWithOnlyLoneSurrogatesReplaced(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	note := "truncated byte \xed\xb3\x83, explicit pair \xed\xa0\xbc\xed\xbe\xae"
	want := "truncated byte " + string(utf8.RuneError) + ", explicit pair \xf0\x9f\x8e\xae"
	stored := func(id, what string) {
		t.Helper()
		raw := fencedText(t, st, `SELECT result_json FROM admissions WHERE admission_id = ?`, id)
		found, err := l.SettledResult(ctx, id, nil)
		if !utf8.ValidString(raw) || err != nil || found == nil || found.Result.Value("note") != want {
			t.Fatalf("%s stored as %q, decoded=%+v, %v, want note %q", what, raw, found, err, want)
		}
	}
	a := admAdmit(t, l, admInput(epoch, session, "settle", "hello"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	if _, err := l.Settle(ctx, claimed.Fence(), a.ID, authority.OutcomeCompleted, map[string]any{"note": note}, nil, nil); err != nil {
		t.Fatal(err)
	}
	stored(a.ID, "settled result")
	b := admAdmit(t, l, admInput(epoch, session, "recover", "hello again"), true)
	second := admClaim(t, l, epoch, session, b.ID)
	if _, err := l.MarkUnknown(ctx, second.Fence(), b.ID, nil); err != nil {
		t.Fatal(err)
	}
	resolved, err := l.ResolveUnknown(ctx, epoch, b.ID, second.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeCompleted,
		Result: map[string]any{"note": note}})
	if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeCompleted {
		t.Fatalf("ResolveUnknown() with captured result = %+v, %v", resolved, err)
	}
	stored(b.ID, "captured result")
}
