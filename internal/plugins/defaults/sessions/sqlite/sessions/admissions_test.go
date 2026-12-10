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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// admOpen opens a store in a new folder, begins an epoch for it and makes a session, and returns the store, its ledger, the epoch and
// the session
func admOpen(t *testing.T) (*store, authority.Admissions, authority.Epoch, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	return st, ledger{st}, begunEpoch(t, st, "ledger"), authoritySession(t, st)
}

// admInput returns an input of the local sender to the session under the request id, with the text as its payload
func admInput(epoch authority.Epoch, session, request, text string) authority.Input {
	return authority.Input{Epoch: epoch, Principal: "local:p", Session: session, Request: request, Payload: map[string]any{"text": text}}
}

// admAdmit admits the input and fails the test when the admission fails or its row was not created as wanted
func admAdmit(t *testing.T, l authority.Admissions, in authority.Input, created bool) authority.Admission {
	t.Helper()
	row, made, err := l.Admit(t.Context(), in)
	if err != nil || made != created {
		t.Fatalf("Admit(%s) = %+v, %v, %v, want created %v", in.Request, row, made, err, created)
	}
	return row
}

// admClaim claims the front of the queue of the session and fails the test unless the claim started the input with the id
func admClaim(t *testing.T, l authority.Admissions, epoch authority.Epoch, session, id string) *authority.ClaimedAdmission {
	t.Helper()
	claimed, moved, err := l.Claim(t.Context(), epoch, session, nil, authority.QueueHead{})
	if err != nil || moved || claimed == nil || claimed.ID != id {
		t.Fatalf("Claim() = %+v, %v, %v, want the input %s", claimed, moved, err, id)
	}
	return claimed
}

// admSettle settles the claimed turn completed with no result and fails the test when the settlement fails
func admSettle(t *testing.T, l authority.Admissions, claimed *authority.ClaimedAdmission) {
	t.Helper()
	if _, err := l.Settle(t.Context(), claimed.Fence(), claimed.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatalf("Settle(%s): %v", claimed.ID, err)
	}
}

// admStatus returns the status and the outcome of the input as status:outcome
func admStatus(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT status || ':' || COALESCE(outcome, '') FROM admissions WHERE admission_id = ?`, id)
}

// admTail returns the newest active message of the session as role:display kind:text
func admTail(t *testing.T, st *store, session string) string {
	t.Helper()
	return fencedText(t, st, `SELECT role || ':' || COALESCE(display_kind, '') || ':' || content FROM messages WHERE session_id = ? AND active = 1
		ORDER BY id DESC LIMIT 1`, session)
}

// admActive returns the ids of the active messages of the session in order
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

// admNumber returns the one integer the query reads
func admNumber(t *testing.T, st *store, query string, args ...any) int64 {
	t.Helper()
	n, err := strconv.ParseInt(fencedText(t, st, query, args...), 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// admWritten appends the messages to the session, which the store makes this process own first
func admWritten(t *testing.T, st *store, session string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Own(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(t.Context(), session, list...); err != nil {
		t.Fatal(err)
	}
}

// admGuard is a member guard of a hosted room that counts its calls and refuses the member when refuse is set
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

// The store declares the Admissions capability, because the ledger facet keeps every admission
func TestLedgerDeclaresAdmissions(t *testing.T) {
	t.Parallel()
	st, _, _, _ := admOpen(t)
	if !st.Capabilities().Admissions {
		t.Fatal("the store does not declare the Admissions capability")
	}
}

// An exact retry answers the row it made, also with another client stamp and after its turn ended; another payload or intent under the
// same sender, session and request id is refused; every row takes the next sequence number; and the checks before the store refuse
// without a write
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
		t.Fatalf("the admitted input reads %+v", first)
	}
	restamped := in
	restamped.Payload = map[string]any{"text": "hello", authority.SurfaceKey: map[string]any{authority.ClientKey: "app-2"}}
	for _, again := range []authority.Input{in, restamped} {
		if replay := admAdmit(t, l, again, false); replay.ID != first.ID || replay.Seq != first.Seq {
			t.Fatalf("the retry answered %+v, want the row %s", replay, first.ID)
		}
	}
	changed := in
	changed.Payload = map[string]any{"text": "bye"}
	steer := in
	steer.Intent = authority.IntentSteer
	for _, other := range []authority.Input{changed, steer} {
		if _, _, err := l.Admit(ctx, other); !errors.Is(err, authority.AdmittedConflict()) {
			t.Fatalf("another input under a spent request id answered %v", err)
		}
	}
	second := admAdmit(t, l, admInput(epoch, session, "req-2", "again"), true)
	if second.Seq <= first.Seq {
		t.Fatalf("the second input took the sequence number %d after %d", second.Seq, first.Seq)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, first.ID))
	if replay := admAdmit(t, l, in, false); replay.ID != first.ID || replay.Status != authority.AdmissionTerminal ||
		replay.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the retry after the turn answered %+v", replay)
	}
	_, _, err := l.Admit(ctx, admInput(epoch+1, session, "req-3", "x"))
	staleEpoch(t, err, "an admission under an epoch this process does not hold")
	_, _, err = l.Admit(ctx, admInput(epoch, session, "", "x"))
	refusedWith(t, err, fault.ReasonInvalidParams, "an empty request id")
	bad := admInput(epoch, session, "req-4", "x")
	bad.Intent = "shout"
	_, _, err = l.Admit(ctx, bad)
	refusedWith(t, err, fault.ReasonInvalidParams, "an intent outside the list")
	_, _, err = l.Admit(ctx, admInput(epoch, "no-such-session", "req-5", "x"))
	refusedWith(t, err, fault.ReasonNotFound, "a session the store does not have")
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 2 {
		t.Fatalf("the ledger holds %d rows after the refusals, want 2", n)
	}
}

// A session holds at most authority.QueueMax queued inputs, also while its queue waits behind an unknown turn. An exact replay passes the
// cap and the gate, and a gate refusal writes nothing
func TestLedgerCapsTheQueue(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	var ids []string
	for i := range authority.QueueMax {
		ids = append(ids, admAdmit(t, l, admInput(epoch, session, fmt.Sprintf("req-%d", i), "hi"), true).ID)
	}
	_, _, err := l.Admit(ctx, admInput(epoch, session, "over", "hi"))
	refusedWith(t, err, fault.ReasonQueueFull, "the input past the cap")
	admAdmit(t, l, admInput(epoch, session, "req-0", "hi"), false)
	if _, err := l.Cancel(ctx, epoch, ids[0]); err != nil {
		t.Fatal(err)
	}
	gate := authority.GateRefusal{Reason: "draining", Field: "process", Detail: "the process is stopping"}.Gate()
	gated := admInput(epoch, session, "gated", "hi")
	gated.Gate = gate
	_, _, err = l.Admit(ctx, gated)
	refusedWith(t, err, "draining", "the input the gate refused")
	replay := admInput(epoch, session, "req-1", "hi")
	replay.Gate = gate
	admAdmit(t, l, replay, false)
	queued := `SELECT COUNT(*) FROM admissions WHERE session_id = ? AND status = 'queued'`
	if n := admNumber(t, st, queued, session); n != authority.QueueMax-1 {
		t.Fatalf("%d inputs wait after the cancel and the gate, want %d", n, authority.QueueMax-1)
	}
	claimed := admClaim(t, l, epoch, session, ids[1])
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), ids[1], nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	admAdmit(t, l, admInput(epoch, session, "fill-1", "hi"), true)
	admAdmit(t, l, admInput(epoch, session, "fill-2", "hi"), true)
	_, _, err = l.Admit(ctx, admInput(epoch, session, "over-2", "hi"))
	refusedWith(t, err, fault.ReasonQueueFull, "the input past the cap behind an unknown turn")
}

// A claim starts the oldest queued input under the next generation and the epoch of the caller, only while no turn of the session or of
// its conversation runs, and starts nothing when the front of the queue moved away from the head the caller saw
func TestLedgerClaimsTheQueueInOrder(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "first"), true)
	b := admAdmit(t, l, admInput(epoch, session, "b", "second"), true)
	c := admAdmit(t, l, admInput(epoch, session, "c", "third"), true)
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(b.ID)); claimed != nil || !moved || err != nil {
		t.Fatalf("a claim behind a moved head answered %+v, %v, %v", claimed, moved, err)
	}
	mark := admNumber(t, st, `SELECT COALESCE(MAX(id), 0) FROM messages`)
	first, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(a.ID))
	if err != nil || moved || first == nil || first.ID != a.ID || first.Status != authority.AdmissionStarted || first.OwnerEpoch != epoch ||
		first.Generation != 1 || first.Attempts != 1 || first.Started.IsZero() || first.QueuedEpoch != epoch || first.TranscriptMark != mark {
		t.Fatalf("the claim answered %+v, %v, %v", first, moved, err)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 1 {
		t.Fatalf("the session is at generation %d after the claim", generation)
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); claimed != nil || moved || err != nil {
		t.Fatalf("a claim beside a running turn answered %+v, %v, %v", claimed, moved, err)
	}
	settled, err := l.Settle(ctx, first.Fence(), a.ID, authority.OutcomeCompleted, nil, nil, nil)
	if err != nil || settled.Status != authority.AdmissionTerminal || settled.Outcome != authority.OutcomeCompleted || settled.Settled.IsZero() {
		t.Fatalf("Settle() = %+v, %v", settled, err)
	}
	if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); revision != 1 {
		t.Fatalf("the session is at revision %d after one settlement", revision)
	}
	second, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(b.ID))
	if err != nil || moved || second == nil || second.ID != b.ID || second.Generation != 2 {
		t.Fatalf("the second claim answered %+v, %v, %v", second, moved, err)
	}
	admSettle(t, l, second)
	admSettle(t, l, admClaim(t, l, epoch, session, c.ID))
	for _, head := range []authority.QueueHead{{}, authority.HeadAt("")} {
		if claimed, moved, err := l.Claim(ctx, epoch, session, nil, head); claimed != nil || moved || err != nil {
			t.Fatalf("a claim on an empty queue answered %+v, %v, %v", claimed, moved, err)
		}
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt(c.ID)); claimed != nil || !moved || err != nil {
		t.Fatalf("a claim that saw an input the queue no longer holds answered %+v, %v, %v", claimed, moved, err)
	}
	// A running execution on the session a summary continued into this one holds the queue too
	parent := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET end_reason = 'compression', ended_at = 1 WHERE id = ?`, parent)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, parent, session)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('sibling-run', ?, 'compute', ?, 1, 'running', 'digest')`, parent, int64(epoch))
	d := admAdmit(t, l, admInput(epoch, session, "d", "fourth"), true)
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); claimed != nil || moved || err != nil {
		t.Fatalf("a claim beside a running execution of the conversation answered %+v, %v, %v", claimed, moved, err)
	}
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'sibling-run'`)
	if fourth := admClaim(t, l, epoch, session, d.ID); fourth.Generation != 4 {
		t.Fatalf("the fourth claim took generation %d", fourth.Generation)
	}
	_, _, err = l.Claim(ctx, epoch, session, authority.GateRefusal{Reason: "draining"}.Gate(), authority.QueueHead{})
	refusedWith(t, err, "draining", "a claim the gate refused")
	_, _, err = l.Claim(ctx, epoch+1, session, nil, authority.QueueHead{})
	staleEpoch(t, err, "a claim under an epoch this process does not hold")
}

// An unknown turn holds the queue of its session, refuses its cancel and stops a rehome of the queue, until ResolveUnknown at its exact
// generation ends it with a boundary on the open transcript. An unknown execution of the conversation holds the queue on its own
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
	refusedWith(t, err, fault.ReasonStaleGeneration, "a mark under another generation")
	_, _, err = l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	var unknown *fault.UnknownExecution
	if !errors.As(err, &unknown) || unknown.ID != session {
		t.Fatalf("a claim behind an unknown turn answered %v", err)
	}
	_, err = l.Cancel(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "the cancel of an unknown turn")
	other := authoritySession(t, st)
	if moved, err := l.RehomeQueued(ctx, epoch, session, other, "local:"); err != nil || len(moved) != 0 {
		t.Fatalf("a rehome behind an unknown turn moved %v, %v", moved, err)
	}
	if lost, err := l.ListUnknown(ctx); err != nil || len(lost) != 1 || lost[0].ID != a.ID || lost[0].Attempts != 1 || lost[0].Started.IsZero() {
		t.Fatalf("ListUnknown() = %+v, %v", lost, err)
	}
	_, err = l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation+1, "", nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a resolution at another generation")
	for range 2 {
		resolved, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", nil)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeInterrupted {
			t.Fatalf("ResolveUnknown() = %+v, %v", resolved, err)
		}
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("the transcript ends %q after the resolution", tail)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND display_kind = ?`, session, ledgerFailedTurn); n != 1 {
		t.Fatalf("the transcript holds %d boundaries after a replayed resolution", n)
	}
	admSettle(t, l, admClaim(t, l, epoch, session, b.ID))
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('lost-run', ?, 'cron', ?, 2, 'unknown', 'digest')`, session, int64(epoch))
	admAdmit(t, l, admInput(epoch, session, "c", "later"), true)
	_, _, err = l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "a claim behind an unknown execution")
}

// Reclaim starts a turn its process lost again under the epoch of the caller, a new generation and one more attempt, ends the executions
// of the earlier attempts and reserves the execution of the new one. It refuses while other work of the conversation is unknown or runs,
// and leaves the turn of a live process to that process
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
		t.Fatalf("the turn of the process that ended reads %q", got)
	}
	ledgerInsert(t, st, "other", session, "[]", "unknown", "", int64(dead), 1)
	_, _, err := l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "a reclaim beside another unknown turn")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'interrupted' WHERE admission_id = 'other'`)
	ledgerInsert(t, st, "running", session, "[]", "started", "", int64(epoch), 9)
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonSessionBusy, "a reclaim beside a running turn")
	fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed' WHERE admission_id = 'running'`)
	execute("cron-run", "unknown", dead, 1)
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonUnknownExecution, "a reclaim beside an unknown execution")
	fencedExec(t, st, `UPDATE worker_executions SET status = 'terminal' WHERE execution_id = 'cron-run'`)
	revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
	reclaimed, fence, err := l.Reclaim(ctx, epoch, a.ID)
	if err != nil || reclaimed.Status != authority.AdmissionStarted || reclaimed.OwnerEpoch != epoch || reclaimed.Generation != 2 ||
		reclaimed.Attempts != 2 || fence != (authority.Fence{Epoch: epoch, Generation: 2}) {
		t.Fatalf("Reclaim() = %+v, %+v, %v", reclaimed, fence, err)
	}
	if after := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); after != revision+1 {
		t.Fatalf("the reclaim moved the revision from %d to %d", revision, after)
	}
	executions := `SELECT status || ':' || owner_epoch || ':' || generation || ':' || session_id FROM worker_executions WHERE execution_id = ?`
	if got := fencedText(t, st, executions, first); !strings.HasPrefix(got, "terminal:") {
		t.Fatalf("the execution of the first attempt reads %q", got)
	}
	want := fmt.Sprintf("registered:%d:2:%s", epoch, session)
	if got := fencedText(t, st, executions, first+ledgerAttempt+"2"); got != want {
		t.Fatalf("the reserved execution reads %q, want %q", got, want)
	}
	_, _, err = l.Reclaim(ctx, epoch, a.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a reclaim of a running turn")
	if status, err := l.MarkUnknown(ctx, fence, a.ID, nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	again, fence, err := l.Reclaim(ctx, epoch, a.ID)
	if err != nil || again.Generation != 3 || again.Attempts != 3 || fence.Generation != 3 {
		t.Fatalf("the reclaim of a turn of this process answered %+v, %+v, %v", again, fence, err)
	}
	if got := fencedText(t, st, executions, first+ledgerAttempt+"2"); !strings.HasPrefix(got, "terminal:") {
		t.Fatalf("the execution of the second attempt reads %q", got)
	}
	if got := fencedText(t, st, executions, first+ledgerAttempt+"3"); got != fmt.Sprintf("registered:%d:3:%s", epoch, session) {
		t.Fatalf("the execution of the third attempt reads %q", got)
	}
	if _, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatalf("the reclaimed turn did not settle: %v", err)
	}
	live, _ := openTestStore(t, dir)
	theirs := begunEpoch(t, live, "live")
	mine := authoritySession(t, st)
	ledgerInsert(t, st, "theirs", mine, "[]", "unknown", "", int64(theirs), 1)
	_, _, err = l.Reclaim(ctx, epoch, "theirs")
	refusedWith(t, err, fault.ReasonCoordinationRequired, "a reclaim of the turn of a live process")
	_, _, err = l.Reclaim(ctx, epoch, "missing")
	refusedWith(t, err, fault.ReasonNotFound, "a reclaim of an input the ledger does not have")
}

// ReturnClaim puts a claim whose turn never started back as it was, and refuses once an execution is bound to the turn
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
		t.Fatalf("the session is at generation %d after the return", generation)
	}
	if after := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); after != revision {
		t.Fatalf("the return moved the revision from %d to %d", revision, after)
	}
	claimed = admClaim(t, l, epoch, session, a.ID)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('bound', ?, 'compute', ?, ?, 'registered', 'digest')`, session, int64(epoch), int64(claimed.Generation))
	_, err := l.ReturnClaim(ctx, claimed.Fence(), a.ID, claimed.QueuedEpoch)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the return of a claim an execution is bound to")
}

// A queued input passed to the running turn is decided by the settlement of that turn: steered when its text reached a turn that
// completed, interrupted when it reached one that did not, and queued again at its place when it never reached the agent. The settlement
// stores the result cut to the turn with the reply once, and SettledResult reads it back whole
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
		t.Fatalf("the replayed steer answered %+v, %v, %v", again, fresh, err)
	}
	_, _, err = l.Steer(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, c.ID)
	refusedWith(t, err, fault.ReasonSessionIdle, "a steer to a turn that does not run")
	_, _, err = l.Steer(ctx, fence, a.ID)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "a steer of the running turn itself")
	_, err = l.Cancel(ctx, epoch, b.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the cancel of a passed input")
	if _, _, err := l.Steer(ctx, fence, c.ID); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		if moved, err := l.RevertSteer(ctx, fence, c.ID); err != nil || moved != want {
			t.Fatalf("RevertSteer() = %v, %v, want %v", moved, err, want)
		}
	}
	if got := admStatus(t, st, c.ID); got != "queued:" {
		t.Fatalf("the reverted input reads %q", got)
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
		t.Fatalf("the stored result is %s", stored)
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
			t.Fatalf("the settled result reads back as %s", jsonx.Text(got.Result))
		}
	}
	if got := admStatus(t, st, b.ID); got != "terminal:steered" {
		t.Fatalf("the delivered passed input reads %q", got)
	}
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a second settlement")
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCancelled, nil, nil, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "a settlement outcome outside the list")
	wrong := authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}
	_, err = l.SettledResult(ctx, a.ID, &wrong)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the result read under another fence")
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
		t.Fatalf("the passed inputs of the lost turn read %q", got)
	}
	owner := second.Fence()
	if got, err := l.SettledResult(ctx, c.ID, &owner); err != nil || got == nil || got.Result != nil {
		t.Fatalf("the owner read of an unsettled turn answered %+v, %v", got, err)
	}
	if got, err := l.SettledResult(ctx, c.ID, nil); err != nil || got != nil {
		t.Fatalf("a read of an unsettled turn answered %+v, %v", got, err)
	}
	if _, err := l.ResolveUnknown(ctx, epoch, c.ID, owner.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	_, err = l.SettledResult(ctx, c.ID, &owner)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the owner read of a settled turn that kept no result")
}

// The boundary of a turn lands on the newest transcript along the line of summaries. Its notice is written also after a closed tail,
// replaces the text of a boundary this turn wrote above its transcript mark, and leaves the boundary of an earlier turn alone. A
// resolution without a notice writes the hedged boundary only on an open tail, and a captured result commits without the notice
func TestLedgerBoundaryClosesTheTurnOnTheNewestTranscript(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	child := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET end_reason = 'compression', ended_at = 1 WHERE id = ?`, session)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = 'continuation' WHERE id = ?`, session, child)
	admWritten(t, st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "go on"})
	boundaries := func() int64 {
		return admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND display_kind = ?`, child, ledgerFailedTurn)
	}
	turn := func(request string) *authority.ClaimedAdmission {
		return admClaim(t, l, epoch, session, admAdmit(t, l, admInput(epoch, session, request, "go on"), true).ID)
	}
	first := turn("a")
	stopped := &authority.TurnBoundary{Notice: "You stopped this turn.", Display: map[string]any{"error": "stopped"}}
	if _, err := l.Settle(ctx, first.Fence(), first.ID, authority.OutcomeInterrupted, nil, nil, stopped); err != nil {
		t.Fatal(err)
	}
	if tail := admTail(t, st, child); tail != "assistant:"+ledgerFailedTurn+":You stopped this turn." {
		t.Fatalf("the newest transcript ends %q", tail)
	}
	if card := fencedText(t, st, `SELECT display_metadata FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, child); card != `{"error":"stopped"}` {
		t.Fatalf("the boundary carries the card %q", card)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 {
		t.Fatalf("the session the summary ended got %d messages", n)
	}
	second := turn("b")
	admWritten(t, st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Send it again.", Display: ledgerFailedTurn})
	mark := second.TranscriptMark
	if _, err := l.Settle(ctx, second.Fence(), second.ID, authority.OutcomeInterrupted, nil, nil,
		&authority.TurnBoundary{Notice: "Stopped.", ReplaceAfter: &mark}); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 2 || tail != "assistant:"+ledgerFailedTurn+":Stopped." {
		t.Fatalf("the boundary of the turn was not replaced: %d boundaries, the tail %q", n, tail)
	}
	if card := fencedText(t, st, `SELECT COALESCE(display_metadata, '') FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT 1`, child); card != "" {
		t.Fatalf("the replaced boundary kept the card %q", card)
	}
	third := turn("c")
	later := third.TranscriptMark
	if _, err := l.Settle(ctx, third.Fence(), third.ID, authority.OutcomeFailed, nil, nil, &authority.TurnBoundary{ReplaceAfter: &later}); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 3 || tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("the boundary of an earlier turn was not kept: %d boundaries, the tail %q", n, tail)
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
		t.Fatalf("a resolution without a notice wrote on a closed tail: %d boundaries", n)
	}
	told := lost("e")
	if _, err := l.ResolveUnknown(ctx, epoch, told.ID, told.Generation, "Dropped by you.", nil); err != nil {
		t.Fatal(err)
	}
	if n, tail := boundaries(), admTail(t, st, child); n != 4 || tail != "assistant:"+ledgerFailedTurn+":Dropped by you." {
		t.Fatalf("the notice did not land: %d boundaries, the tail %q", n, tail)
	}
	captured := lost("f")
	resolved, err := l.ResolveUnknown(ctx, epoch, captured.ID, captured.Generation, "Dropped by you.",
		&authority.CapturedResult{Outcome: authority.OutcomeCompleted, Result: map[string]any{"result": map[string]any{"final_response": "done"}}})
	if err != nil || resolved.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the resolution with a captured result answered %+v, %v", resolved, err)
	}
	if n := boundaries(); n != 4 {
		t.Fatalf("the notice stood beside a captured result: %d boundaries", n)
	}
	if got, err := l.SettledResult(ctx, captured.ID, nil); err != nil || got == nil || got.Result == nil {
		t.Fatalf("the captured result reads %+v, %v", got, err)
	}
	refused := lost("g")
	_, err = l.ResolveUnknown(ctx, epoch, refused.ID, refused.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeCancelled,
		Result: map[string]any{}})
	refusedWith(t, err, fault.ReasonInvalidParams, "a captured outcome outside the list")
}

// Recover takes over what epochs that are no longer live left: their started inputs become unknown, the inputs passed to their turns
// settle interrupted, their child executions end and their other live executions become unknown. The work of the caller stays, and a
// second call finds nothing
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
			t.Errorf("the input %s reads %q, want %q", id, got, want)
		}
	}
	for id, want := range map[string]string{"old-run": "unknown", "old-child": "terminal", "my-run": "running"} {
		if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = ?`, id); got != want {
			t.Errorf("the execution %s reads %q, want %q", id, got, want)
		}
	}
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 0 {
		t.Fatalf("the second Recover() = %d, %v", marked, err)
	}
	_, err := l.Recover(ctx, epoch+5)
	staleEpoch(t, err, "a recovery under an epoch this process does not hold")
}

// RehomeQueued moves the queued inputs of a sender to the new session and RetargetAutomation points queued automation at the new
// transcript, each keeping the id, the place in the queue and the exact retry of every input it moved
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
		t.Fatalf("the new session holds %+v, %v", rows, err)
	}
	if rows, err := l.List(ctx, session, true); err != nil || len(rows) != 1 || rows[0].ID != mine.ID {
		t.Fatalf("the old session holds %+v, %v", rows, err)
	}
	if replay := admAdmit(t, l, chat(other, "x"), false); replay.ID != x.ID {
		t.Fatalf("the retry of a moved input answered %+v", replay)
	}
	if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = ?`, x.ID); lineage != `["`+other+`"]` {
		t.Fatalf("the moved input has the lineage %s", lineage)
	}
	for _, id := range []string{session, other} {
		if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id); revision != 1 {
			t.Fatalf("the session %s is at revision %d after the rehome", id, revision)
		}
	}
	_, err = l.RehomeQueued(ctx, epoch, session, other, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "a rehome without a principal prefix")
	_, err = l.RehomeQueued(ctx, epoch, session, "missing", "local:")
	refusedWith(t, err, fault.ReasonNotFound, "a rehome to a session the store does not have")
	automated := func(request, target string) authority.Input {
		in := admInput(epoch, session, request, "tick")
		in.Payload = map[string]any{"text": "tick", "local_automation_v1": map[string]any{"target": target}}
		return in
	}
	tick := admAdmit(t, l, automated("tick", "old-target"), true)
	admAdmit(t, l, automated("keep", "elsewhere"), true)
	moved, err = l.RetargetAutomation(ctx, epoch, session, "local:p", []string{"old-target"}, other)
	if err != nil || !slices.Equal(moved, []string{tick.ID}) {
		t.Fatalf("RetargetAutomation() = %v, %v", moved, err)
	}
	got, err := l.Get(ctx, tick.ID)
	if err != nil || got == nil || got.Session != session || jsonx.Text(got.Payload.Value("local_automation_v1").(*jsonx.Object).Value("target")) != other {
		t.Fatalf("the retargeted input reads %+v, %v", got, err)
	}
	if replay := admAdmit(t, l, automated("tick", other), false); replay.ID != tick.ID {
		t.Fatalf("the retry of a retargeted input answered %+v", replay)
	}
	if revision := admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session); revision != 2 {
		t.Fatalf("the session is at revision %d after the retarget", revision)
	}
	_, err = l.RetargetAutomation(ctx, epoch, session, "local:p", []string{""}, other)
	refusedWith(t, err, fault.ReasonInvalidParams, "a retarget from an empty target")
	claimed := admClaim(t, l, epoch, session, mine.ID)
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), mine.ID, nil); err != nil {
		t.Fatal(err)
	}
	admAdmit(t, l, automated("tock", "old-target"), true)
	if moved, err := l.RetargetAutomation(ctx, epoch, session, "local:p", []string{"old-target"}, other); err != nil || len(moved) != 0 {
		t.Fatalf("a retarget behind an unknown turn moved %v, %v", moved, err)
	}
}

// The reads answer from the live rows and, where the contract says so, from the retired copies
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
	if found, err := l.Find(ctx, "local:p", session, "none"); err != nil || found != nil {
		t.Fatalf("Find() of a request id never sent = %+v, %v", found, err)
	}
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('gone-1', 99, 'idem', 'api:key', 'deleted', 'd', 'queue', 'completed', 1, 1, NULL, 60)`)
	if got, err := l.Get(ctx, "gone-1"); err != nil || got == nil || got.Retired.IsZero() || got.Status != authority.AdmissionTerminal {
		t.Fatalf("Get() of a retired copy = %+v, %v", got, err)
	}
	if got, err := l.Get(ctx, "missing"); err != nil || got != nil {
		t.Fatalf("Get() of a missing input = %+v, %v", got, err)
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
		t.Fatalf("the pending list is %s, want %s", got, want)
	}
	if got, want := ids(l.List(ctx, session, false)), a.ID+","+b.ID+","+c.ID; got != want {
		t.Fatalf("the whole list is %s, want %s", got, want)
	}
	if _, err := l.Cancel(ctx, epoch, c.ID); err != nil {
		t.Fatal(err)
	}
	if latest, err := l.Latest(ctx, session, "resume_v1"); err != nil || latest == nil || latest.ID != c.ID {
		t.Fatalf("Latest() = %+v, %v", latest, err)
	}
	if latest, err := l.Latest(ctx, session, "nothing_v1"); err != nil || latest != nil {
		t.Fatalf("Latest() of a marker no payload has = %+v, %v", latest, err)
	}
	request := "idem"
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Session: &session})); got != a.ID+","+b.ID+","+c.ID {
		t.Fatalf("the match on the session is %s", got)
	}
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Request: &request, Retired: true})); got != "gone-1" {
		t.Fatalf("the match with retired API copies is %q", got)
	}
	if got := ids(l.Match(ctx, authority.AdmissionFilter{Request: &request})); got != "" {
		t.Fatalf("the match without retired copies is %q", got)
	}
	if targets, err := l.PendingTargets(ctx, []authority.AdmissionStatus{authority.AdmissionQueued}, nil); err != nil || !targets[session] ||
		len(targets) != 1 {
		t.Fatalf("PendingTargets() = %v, %v", targets, err)
	}
	api := authority.Principal("api:key")
	if targets, err := l.PendingTargets(ctx, []authority.AdmissionStatus{authority.AdmissionQueued}, &api); err != nil || len(targets) != 0 {
		t.Fatalf("PendingTargets() of another sender = %v, %v", targets, err)
	}
	if targets, err := l.PendingTargets(ctx, nil, nil); err != nil || len(targets) != 0 {
		t.Fatalf("PendingTargets() of no statuses = %v, %v", targets, err)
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
		t.Fatalf("Busy() of a session with a queued input = %v, %v", busy, err)
	}
	if busy, err := l.Busy(ctx, other, other); err != nil || busy {
		t.Fatalf("Busy() of an idle session = %v, %v", busy, err)
	}
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('other-run', ?, 'compute', ?, 1, 'registered', 'digest')`, other, int64(epoch))
	if busy, err := l.Busy(ctx, session+"x", other); err != nil || !busy {
		t.Fatalf("Busy() of a target with a live execution = %v, %v", busy, err)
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
		t.Fatalf("UnfinalizedWebhooks() after the end = %v, %v", open, err)
	}
}

// The extras of an input run inside its admission after the cap and the gate: the input it supersedes and the one it replaces are
// cancelled, an API request id names one session, a completion is folded in only while it is the last input queued, and the member check
// of a hosted room holds until the write ended. Each refusal admits nothing
func TestLedgerRunsTheExtrasOfAnInput(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	tick := admAdmit(t, l, admInput(epoch, session, "tick", "tick"), true)
	next := admInput(epoch, session, "next", "next")
	next.Supersedes = tick.ID
	admAdmit(t, l, next, true)
	if got := admStatus(t, st, tick.ID); got != "terminal:cancelled" {
		t.Fatalf("the superseded input reads %q", got)
	}
	late := admInput(epoch, session, "late", "late")
	late.Supersedes = tick.ID
	_, _, err := l.Admit(ctx, late)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a supersede of an input that left the queue")
	old := admAdmit(t, l, admInput(epoch, session, "old", "old"), true)
	fresh := admInput(epoch, session, "fresh", "fresh")
	fresh.Replaces = old.ID
	admAdmit(t, l, fresh, true)
	admAdmit(t, l, fresh, false)
	if got := admStatus(t, st, old.ID); got != "terminal:cancelled" {
		t.Fatalf("the replaced input reads %q", got)
	}
	misnamed := fresh
	misnamed.Replaces = tick.ID
	_, _, err = l.Admit(ctx, misnamed)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a replay that names another replaced input")
	again := admInput(epoch, session, "again", "again")
	again.Replaces = old.ID
	_, _, err = l.Admit(ctx, again)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "a replacement of an input that left the queue")
	api := func(session, request string, own bool) authority.Input {
		in := admInput(epoch, session, request, "api")
		in.Principal = authority.PrincipalAPI.With("key-1")
		in.Target = &authority.APITarget{Settings: map[string]any{"model": "model-a"}, ClientKey: own}
		return in
	}
	admAdmit(t, l, api(session, "idem-1", true), true)
	if model := fencedText(t, st, `SELECT json_extract(model_config, '$.api_settings.model') FROM sessions WHERE id = ?`, session); model != "model-a" {
		t.Fatalf("the API settings of the session read %q", model)
	}
	other := authoritySession(t, st)
	_, _, err = l.Admit(ctx, api(other, "idem-1", true))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a request id of an API client sent to a second session")
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('spent', 5, 'idem-2', 'api:key-1', 'deleted', 'd', 'queue', 'completed', 1, 1, NULL, 60)`)
	_, _, err = l.Admit(ctx, api(other, "idem-2", true))
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a client key a deleted session spent")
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
		t.Fatalf("the folded completion reads %q", got)
	}
	folded := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, f1.ID)
	if !strings.Contains(folded, ledgerFolded) || strings.Contains(folded, "identities") {
		t.Fatalf("the folded completion keeps %s", folded)
	}
	f3 := folding("f3")
	folding("f4")
	stale := admInput(epoch, other, "stale-batch", "batch")
	stale.Fold = &authority.QueuedFold{Admission: f3.ID}
	_, _, err = l.Admit(ctx, stale)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a fold of a completion that is not last in the queue")
	guard := &admGuard{}
	hosted := admInput(epoch, session, "hosted-1", "from a member")
	hosted.Hosted = guard
	admAdmit(t, l, hosted, true)
	if guard.ready != 1 || guard.held != 1 || guard.released != 1 {
		t.Fatalf("the member guard was called %+v", guard)
	}
	guard.refuse = true
	refusedMember := admInput(epoch, session, "hosted-2", "from a revoked member")
	refusedMember.Hosted = guard
	_, _, err = l.Admit(ctx, refusedMember)
	refusedWith(t, err, fault.ReasonPermissionDenied, "an input from a member the room refused")
	hosted.Hosted = guard
	admAdmit(t, l, hosted, false)
	for request, want := range map[string]int64{"late": 0, "again": 0, "stale-batch": 0, "hosted-2": 0, "batch": 1} {
		if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = ?`, request); n != want {
			t.Errorf("the ledger holds %d rows for %s, want %d", n, request, want)
		}
	}
}

// A /retry rewrites the transcript inside its admission: the active messages replaced while they are the ones the caller planned with,
// or a rewind to a message that carries a summary handoff, which keeps the handoff as a hidden row. A transcript that moved, a target
// that changed and a live turn lease refuse the input with a RetryRewriteRefused and admit nothing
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
		t.Fatalf("the active transcript after the replace is %v ending %q", active, admTail(t, st, session))
	}
	moved := admInput(epoch, session, "retry-2", "first")
	moved.Rewrite = &authority.ActiveReplace{Session: session, Active: planned}
	_, _, err := l.Admit(ctx, moved)
	var refused *authority.RetryRewriteRefused
	if !errors.As(err, &refused) || refused.Session != session || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a replace of a moved transcript answered %v", err)
	}
	carrier := contexts.PriorHeader + "\nsend it again\n\n" + contexts.Delimiter + "\n" + contexts.Handoff + " earlier turns\n" + contexts.EndMarker
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: carrier, Summary: true},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer"})
	active := admActive(t, st, session)
	target := active[len(active)-2]
	changed := admInput(epoch, session, "retry-3", "send it again")
	changed.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "something else"}
	if _, _, err := l.Admit(ctx, changed); !errors.As(err, &refused) {
		t.Fatalf("a rewind to a changed message answered %v", err)
	}
	holder := st.self() + ":turn"
	fencedExec(t, st, `INSERT INTO session_turn_leases (conversation_id, holder, acquired_at, expires_at) VALUES
		((SELECT COALESCE(NULLIF(conversation_id, ''), id) FROM sessions WHERE id = ?), ?, 1, 9e9)`, session, holder)
	leased := admInput(epoch, session, "retry-4", "send it again")
	leased.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "send it again"}
	if _, _, err := l.Admit(ctx, leased); !errors.As(err, &refused) {
		t.Fatalf("a rewind under a live turn lease answered %v", err)
	}
	fencedExec(t, st, `DELETE FROM session_turn_leases WHERE holder = ?`, holder)
	rewind := admInput(epoch, session, "retry-5", "send it again")
	rewind.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: active, Content: "send it again"}
	admAdmit(t, l, rewind, true)
	after := admActive(t, st, session)
	if len(after) != len(active)-1 || after[len(after)-2] != active[0] {
		t.Fatalf("the active transcript after the rewind is %v, before it %v", after, active)
	}
	kept := fencedText(t, st, `SELECT model_only || ':' || display_kind || ':' || summary || ':' || content FROM messages WHERE id = ?`, after[len(after)-1])
	if kept != "1:hidden:1:"+contexts.HandoffOnly(carrier) {
		t.Fatalf("the kept handoff reads %q", kept)
	}
	if n := admNumber(t, st, `SELECT rewind_count FROM sessions WHERE id = ?`, session); n != 1 {
		t.Fatalf("the session counts %d rewinds", n)
	}
	for request, want := range map[string]int64{"retry-1": 1, "retry-2": 0, "retry-3": 0, "retry-4": 0, "retry-5": 1} {
		if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = ?`, request); n != want {
			t.Errorf("the ledger holds %d rows for %s, want %d", n, request, want)
		}
	}
}

// A settled API input keeps a reference to each inline image it committed in place of its bytes and drops the client history, outside
// the Responses API, in one write that keeps its digest; an input that is no longer a candidate is left alone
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
	responses.Payload = map[string]any{"text": "plain", "api_turn_v1": map[string]any{"history": []any{map[string]any{"role": "user", "content": "kept"}}}}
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
		t.Fatalf("the compacted payload reads %q", got)
	}
	if got := fencedText(t, st, `SELECT json_type(payload_json, '$.api_turn_v1.history') FROM admissions WHERE admission_id = ?`, second.ID); got != "array" {
		t.Fatalf("the Responses input keeps a history of type %q", got)
	}
	if candidates, err := l.CompactionCandidates(ctx); err != nil || len(candidates) != 0 {
		t.Fatalf("CompactionCandidates() after the compaction = %v, %v", candidates, err)
	}
	admAdmit(t, l, chat, false)
	if n, err := l.CompactAPIPayloads(ctx, nil); err != nil || n != 0 {
		t.Fatalf("CompactAPIPayloads() of nothing = %d, %v", n, err)
	}
}

// The media of an input are held while it is not terminal, the API media of every input are held for good, a hosted prompt holds the
// documents it names under the media root, and a message mentions a file by the tail of its path in either form. The retirement
// candidates keep the first record of each path until the collector drops them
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
		t.Fatalf("the unheld media are %s", got)
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "see " + db + "/b.png"})
	mark := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	if got := unheld(0, true); got != "/m/e.png" {
		t.Fatalf("the unheld media after a mention are %s", got)
	}
	if got := unheld(mark, true); got != "/m/b.png,/m/e.png" {
		t.Fatalf("the unheld media past the mark are %s", got)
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
		t.Fatalf("a reference without a path answered %v", err)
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
		t.Fatalf("RetiredCandidates() of spill files = %+v, %v", spill, err)
	}
	if err := l.DropRetiredCandidates(ctx, []string{candidates[0].Key}); err != nil {
		t.Fatal(err)
	}
	if left, err := l.RetiredCandidates(ctx, authority.CandidateMedia); err != nil || len(left) != 0 {
		t.Fatalf("RetiredCandidates() after the drop = %+v, %v", left, err)
	}
}

// A stored result keeps the messages of a turn a summary rebuilt whole, cuts at the turn index the result names, keeps the user row the
// model saw, escapes a _stored value of its own, and reads back the way it was given. A result that is not a JSON object is refused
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
		t.Fatalf("the summarized result reads back as %s", jsonx.Text(summarized))
	}
	indexed := read(map[string]any{"result": map[string]any{"current_turn_user_idx": 1, "final_response": "b", "messages": []any{
		map[string]any{"role": "assistant", "content": "a"},
		map[string]any{"role": "user", "content": "asked", "api_content": "asked with context"},
		map[string]any{"role": "assistant", "content": "b"}}}}, `{"text":"something else"}`)
	inner, _ := indexed.Value("result").(*jsonx.Object)
	row, _ := inner.Value("_turn_user_row").(*jsonx.Object)
	if list := messages(indexed); len(list) != 1 || jsonx.Text(list[0].(*jsonx.Object).Value("content")) != "b" ||
		jsonx.Text(row.Value("api_content")) != "asked with context" {
		t.Fatalf("the indexed result reads back as %s", jsonx.Text(indexed))
	}
	if _, err := ledgerResult([]any{"not", "an", "object"}, `{}`); err == nil {
		t.Fatal("a result that is not an object was stored")
	} else {
		refusedWith(t, err, fault.ReasonInvalidParams, "a result that is not an object")
	}
	_, err := loadResult(`[1]`)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "a stored result that is not an object")
}

// admDrainAfter returns a gate that is open on its first open reads and draining after, and the count of its reads: the drain flag of the
// owner as the store reads it at the gate point of each attempt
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

// admConflict fails the test unless err is the admission_conflict refusal that names the request id as already admitted
func admConflict(t *testing.T, err error, what string) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != authority.AdmittedField || refusal.Detail != authority.AdmittedDetail {
		t.Fatalf("%s: got %v, want the admission_conflict refusal of a request id admitted before", what, err)
	}
}

// admRevision returns the runtime revision of the session
func admRevision(t *testing.T, st *store, session string) int64 {
	t.Helper()
	return admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// admIDs returns the admission ids of the rows in order, joined by commas, or the text of err when the read failed, which no list of ids
// a test expects equals
func admIDs(rows []authority.Admission, err error) string {
	if err != nil {
		return "the read failed: " + err.Error()
	}
	var out []string
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return strings.Join(out, ",")
}

// A gate is answered inside the write: on the admission after the queue cap, read on every attempt, and never on an exact replay; on the
// claim right after the epoch fence, so it refuses before the session is read, before its unknown turn and before the head of its queue.
// A refused claim writes nothing. A head names the input the caller saw at the front, or none, and the claim carries the highest
// message id and the epoch the row held while queued
func TestLedgerClaimAnswersItsGateRightAfterTheEpoch(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	draining := func(err error, what string) {
		t.Helper()
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != "runtime_draining" || refusal.Field != "runtime" || refusal.Detail != "draining" {
			t.Fatalf("%s: got %v, want the gate's refusal with its field and detail", what, err)
		}
	}
	if claimed, moved, err := l.Claim(ctx, epoch, session, nil, authority.HeadAt("")); claimed != nil || moved || err != nil {
		t.Fatalf("a claim that saw nothing queued on an empty queue answered %+v, %v, %v", claimed, moved, err)
	}
	open, reads := admDrainAfter(1)
	in := admInput(epoch, session, "r0", "r0")
	in.Gate = open
	first := admAdmit(t, l, in, true)
	if *reads < 1 {
		t.Fatal("the admission never read its gate")
	}
	closed, _ := admDrainAfter(0)
	refused := admInput(epoch, session, "r1", "r1")
	refused.Gate = closed
	_, _, err := l.Admit(ctx, refused)
	draining(err, "an admission the gate refused")
	replayGate, replayReads := admDrainAfter(0)
	in.Gate = replayGate
	if replay := admAdmit(t, l, in, false); replay.ID != first.ID || *replayReads != 0 {
		t.Fatalf("the exact replay answered %+v after %d reads of its gate", replay, *replayReads)
	}
	lost := authoritySession(t, st)
	stuck := admAdmit(t, l, admInput(epoch, lost, "s", "s"), true)
	if _, err := l.MarkUnknown(ctx, admClaim(t, l, epoch, lost, stuck.ID).Fence(), stuck.ID, nil); err != nil {
		t.Fatal(err)
	}
	gate := authority.GateRefusal{Reason: "runtime_draining", Field: "runtime", Detail: "draining"}.Gate()
	_, _, err = l.Claim(ctx, epoch+1, session, gate, authority.QueueHead{})
	staleEpoch(t, err, "a gated claim under an epoch this process does not hold")
	for _, target := range []string{session, "absent", lost} {
		_, _, err := l.Claim(ctx, epoch, target, gate, authority.QueueHead{})
		draining(err, "a gated claim of "+target)
	}
	if got := admStatus(t, st, first.ID); got != "queued:" {
		t.Fatalf("the input reads %q after the refused claims", got)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 0 {
		t.Fatalf("the refused claims moved the session to generation %d", generation)
	}
	_, _, err = l.Claim(ctx, epoch, "absent", nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonNotFound, "a claim of a session the store does not have")
	for _, head := range []authority.QueueHead{authority.HeadAt(""), authority.HeadAt("someone-else")} {
		if claimed, moved, err := l.Claim(ctx, epoch, session, nil, head); claimed != nil || !moved || err != nil {
			t.Fatalf("a claim behind the head %+v answered %+v, %v, %v", head, claimed, moved, err)
		}
	}
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "before the claim"})
	shut, _ := admDrainAfter(0)
	_, _, err = l.Claim(ctx, epoch, session, shut, authority.HeadAt(first.ID))
	draining(err, "a claim whose callable gate drains")
	opened, _ := admDrainAfter(1)
	claimed, moved, err := l.Claim(ctx, epoch, session, opened, authority.HeadAt(first.ID))
	mark := admNumber(t, st, `SELECT MAX(id) FROM messages`)
	if err != nil || moved || claimed == nil || claimed.ID != first.ID || claimed.Status != authority.AdmissionStarted || claimed.Generation != 1 ||
		claimed.QueuedEpoch != epoch || mark == 0 || claimed.TranscriptMark != mark {
		t.Fatalf("the claim of the head answered %+v, %v, %v with the mark %d", claimed, moved, err, mark)
	}
}

// ReturnClaim checks the epoch and then the row, puts back the epoch the row held while queued, keeps its place in the queue, and answers
// a returned or never claimed row unchanged. A claim token the store moved past is stale_generation: another generation, a passed input
// bound to the claim, a session at another generation, a settled turn and an unknown turn, and none of them writes
func TestLedgerReturnClaimRefusesEveryStaleToken(t *testing.T) {
	t.Parallel()
	st, l, first, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(first, session, "a", "a"), true)
	b := admAdmit(t, l, admInput(first, session, "b", "b"), true)
	epoch := begunEpoch(t, st, "restarted")
	claimed := admClaim(t, l, epoch, session, a.ID)
	if claimed.QueuedEpoch != first || claimed.OwnerEpoch != epoch {
		t.Fatalf("the claim reads %+v, want the queued epoch %d and the owner epoch %d", claimed, first, epoch)
	}
	fence := claimed.Fence()
	revision := admRevision(t, st, session)
	_, err := l.ReturnClaim(ctx, authority.Fence{Epoch: first, Generation: fence.Generation}, a.ID, first)
	staleEpoch(t, err, "a return under a retired epoch")
	_, err = l.ReturnClaim(ctx, fence, "absent", first)
	refusedWith(t, err, fault.ReasonNotFound, "a return of an input the ledger does not have")
	_, err = l.ReturnClaim(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, a.ID, first)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a return under another generation")
	for range 2 {
		back, err := l.ReturnClaim(ctx, fence, a.ID, claimed.QueuedEpoch)
		if err != nil || back.Status != authority.AdmissionQueued || back.OwnerEpoch != first || back.Generation != 0 || back.Seq != a.Seq ||
			back.Attempts != 0 || !back.Started.IsZero() {
			t.Fatalf("ReturnClaim() = %+v, %v", back, err)
		}
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != int64(fence.Generation)-1 {
		t.Fatalf("the session is at generation %d after the return", generation)
	}
	if after := admRevision(t, st, session); after != revision {
		t.Fatalf("the return moved the revision from %d to %d", revision, after)
	}
	if never, err := l.ReturnClaim(ctx, fence, b.ID, 0); err != nil || never.ID != b.ID || never.Status != authority.AdmissionQueued ||
		never.OwnerEpoch != first || never.Seq != b.Seq {
		t.Fatalf("the return of an input never claimed answered %+v, %v", never, err)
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
	stale("the return of a claim a passed input is bound to")
	if moved, err := l.RevertSteer(ctx, fence, b.ID); err != nil || !moved {
		t.Fatalf("RevertSteer() = %v, %v", moved, err)
	}
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = runtime_generation + 1 WHERE id = ?`, session)
	stale("the return of a claim whose session moved to another generation")
	fencedExec(t, st, `UPDATE sessions SET runtime_generation = runtime_generation - 1 WHERE id = ?`, session)
	if got := admStatus(t, st, a.ID); got != "started:" {
		t.Fatalf("the claim reads %q after the refused returns", got)
	}
	admSettle(t, l, again)
	stale("the return of a settled turn")
	later := admClaim(t, l, epoch, session, b.ID)
	next := begunEpoch(t, st, "again")
	_, err = l.ReturnClaim(ctx, authority.Fence{Epoch: next, Generation: later.Generation}, b.ID, first)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the return of a turn its epoch left unknown")
	if got := admStatus(t, st, b.ID); got != "unknown:" {
		t.Fatalf("the turn of the retired epoch reads %q", got)
	}
}

// MarkUnknown refuses another generation, a queued input and a missing one, marks the started turn unknown with its passed inputs
// settled and the revision moved forward once, and answers an unknown or terminal row with its status without a write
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
	refusedWith(t, err, fault.ReasonStaleGeneration, "a mark under another generation")
	_, err = l.MarkUnknown(ctx, claimed.Fence(), c.ID, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a mark of a queued input")
	_, err = l.MarkUnknown(ctx, claimed.Fence(), "absent", nil)
	refusedWith(t, err, fault.ReasonNotFound, "a mark of an input the ledger does not have")
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, map[string]bool{b.ID: true}); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	if got := admStatus(t, st, b.ID); got != "terminal:interrupted" {
		t.Fatalf("the delivered passed input reads %q", got)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("the mark moved the revision from %d to %d", revision, after)
	}
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("the repeated mark answered %s, %v", status, err)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("the repeated mark moved the revision to %d", after)
	}
	if _, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	resolved := admRevision(t, st, session)
	if resolved != revision+2 {
		t.Fatalf("the resolution moved the revision from %d to %d", revision+1, resolved)
	}
	if status, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil || status != authority.AdmissionTerminal {
		t.Fatalf("the mark of a settled turn answered %s, %v", status, err)
	}
	if after := admRevision(t, st, session); after != resolved {
		t.Fatalf("the mark of a settled turn moved the revision from %d to %d", resolved, after)
	}
}

// Settle checks the outcome before the epoch, then the row and the fence. A failure inside its write rolls back the executions it ended,
// the boundary it wrote and the passed inputs it decided, and the retry settles the whole turn once: the executions on the session and on
// the session its lineage reached last end, a delivered passed input is steered, one never delivered goes back to its place, the stored
// result keeps the turn's work from before a steer, and the next claim takes the next generation. Cancel answers a settled input
// unchanged and refuses a running one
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
	refusedWith(t, err, fault.ReasonStaleGeneration, "the settlement of an input no turn took")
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
	refusedWith(t, err, fault.ReasonInvalidParams, "a cancelled settlement under a stale epoch")
	_, err = l.Settle(ctx, fence, "absent", authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonNotFound, "the settlement of an input the ledger does not have")
	_, err = l.Settle(ctx, authority.Fence{Epoch: epoch, Generation: fence.Generation + 1}, a.ID, authority.OutcomeCompleted, nil, nil, nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a settlement under another generation")
	_, err = l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, map[string]any{"result": math.NaN()}, map[string]bool{b.ID: true},
		&authority.TurnBoundary{Notice: "Stopped."})
	refusedWith(t, err, fault.ReasonInvalidParams, "a settlement whose result has no JSON form")
	executions := `SELECT group_concat(status, ',') FROM (SELECT status FROM worker_executions WHERE execution_id IN ('turn-run', 'tip-run')
		ORDER BY execution_id)`
	if got := fencedText(t, st, executions); got != "registered,registered" {
		t.Fatalf("the executions of the turn read %q after the rolled back settlement", got)
	}
	if got := admStatus(t, st, a.ID) + " " + admStatus(t, st, b.ID); got != "started: terminal:steering" {
		t.Fatalf("the turn and its passed input read %q after the rolled back settlement", got)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 || admRevision(t, st, session) != revision ||
		fencedText(t, st, `SELECT COALESCE(result_json, '') FROM admissions WHERE admission_id = ?`, a.ID) != "" {
		t.Fatalf("the rolled back settlement left %d messages, the revision %d or a stored result", n, admRevision(t, st, session))
	}
	seq := fencedText(t, st, `SELECT seq FROM admissions WHERE admission_id = ?`, c.ID)
	messages := []any{
		map[string]any{"role": "user", "content": "[System: model changed]\n\n" + prompt},
		map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c1", "type": "function",
			"function": map[string]any{"name": "t", "arguments": "{}"}}}},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "out"},
		map[string]any{"role": "user", "content": "keep going", "display_kind": "steer"},
		map[string]any{"role": "assistant", "content": "done"},
	}
	result := map[string]any{"result": map[string]any{"final_response": "done", "messages": messages}}
	settled, err := l.Settle(ctx, fence, a.ID, authority.OutcomeCompleted, result, map[string]bool{b.ID: true, c.ID: false}, nil)
	if err != nil || settled.Status != authority.AdmissionTerminal || settled.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the retried settlement answered %+v, %v", settled, err)
	}
	if got := fencedText(t, st, executions); got != "terminal,terminal" {
		t.Fatalf("the executions of the turn read %q after the settlement", got)
	}
	row := `SELECT status || ':' || COALESCE(outcome, '') || ':' || COALESCE(generation, '') || ':' || (settled_at IS NULL) || ':' || seq
		FROM admissions WHERE admission_id = ?`
	if got := fencedText(t, st, row, b.ID); !strings.HasPrefix(got, "terminal:steered:"+strconv.FormatInt(int64(fence.Generation), 10)+":0:") {
		t.Fatalf("the delivered passed input reads %q", got)
	}
	if got := fencedText(t, st, row, c.ID); got != "queued:::1:"+seq {
		t.Fatalf("the passed input that was never delivered reads %q", got)
	}
	if after := admRevision(t, st, session); after != revision+1 {
		t.Fatalf("the settlement moved the revision from %d to %d", revision, after)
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
		t.Fatalf("the stored result keeps the roles %v", roles)
	}
	if again, err := l.Cancel(ctx, epoch, a.ID); err != nil || again.Status != authority.AdmissionTerminal || again.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the cancel of a settled input answered %+v, %v", again, err)
	}
	_, err = l.Cancel(ctx, epoch, "absent")
	refusedWith(t, err, fault.ReasonNotFound, "the cancel of an input the ledger does not have")
	next := admClaim(t, l, epoch, session, c.ID)
	if next.Generation != fence.Generation+1 {
		t.Fatalf("the next claim took generation %d after %d", next.Generation, fence.Generation)
	}
	_, err = l.Cancel(ctx, epoch, c.ID)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the cancel of a running turn")
}

// ResolveUnknown refuses an input that is not unknown. A capture of the owner epoch of the turn commits its outcome and result, and the
// transcript then gets the hedged boundary on an open tail in place of the notice. A capture from another epoch is left out: the turn
// settles interrupted with no result, and the notice is written. A resolved turn replays
func TestLedgerResolveUnknownCommitsOnlyItsOwnCapture(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	_, err := l.ResolveUnknown(ctx, epoch, a.ID, 1, "", nil)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the resolution of a queued input")
	claimed := admClaim(t, l, epoch, session, a.ID)
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "lost"})
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), a.ID, nil); err != nil {
		t.Fatal(err)
	}
	_, err = l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeRejected,
		Result: map[string]any{}})
	refusedWith(t, err, fault.ReasonInvalidParams, "a captured outcome outside the list")
	captured := &authority.CapturedResult{Outcome: authority.OutcomeCompleted, Result: map[string]any{"result": map[string]any{"final_response": "kept"}}}
	for range 2 {
		resolved, err := l.ResolveUnknown(ctx, epoch, a.ID, claimed.Generation, "ignored", captured)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeCompleted {
			t.Fatalf("the resolution with a capture of this epoch answered %+v, %v", resolved, err)
		}
	}
	found, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || found == nil {
		t.Fatalf("SettledResult() = %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); jsonx.Text(inner.Value("final_response")) != "kept" {
		t.Fatalf("the captured result reads %s", jsonx.Text(found.Result))
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+ledgerHedged {
		t.Fatalf("the transcript ends %q after the captured resolution", tail)
	}
	b := admAdmit(t, l, admInput(epoch, session, "b", "b"), true)
	second := admClaim(t, l, epoch, session, b.ID)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('lost-turn', ?, 'compute', ?, ?, 'registered', 'digest')`, session, int64(epoch), int64(second.Generation))
	next := begunEpoch(t, st, "next")
	execution := `SELECT status FROM worker_executions WHERE execution_id = 'lost-turn'`
	if got := fencedText(t, st, execution); got != "unknown" {
		t.Fatalf("the execution of the lost turn reads %q after its epoch ended", got)
	}
	notice := "An automated delivery was interrupted."
	resolved, err := l.ResolveUnknown(ctx, next, b.ID, second.Generation, notice, &authority.CapturedResult{Outcome: authority.OutcomeCompleted,
		Result: map[string]any{"result": map[string]any{}}})
	if err != nil || resolved.Outcome != authority.OutcomeInterrupted {
		t.Fatalf("the resolution with a capture of another epoch answered %+v, %v", resolved, err)
	}
	if got, err := l.SettledResult(ctx, b.ID, nil); err != nil || got != nil {
		t.Fatalf("the resolution kept the capture of another epoch: %+v, %v", got, err)
	}
	if tail := admTail(t, st, session); tail != "assistant:"+ledgerFailedTurn+":"+notice {
		t.Fatalf("the transcript ends %q after the resolution of another epoch's turn", tail)
	}
	if got := fencedText(t, st, execution); got != "terminal" {
		t.Fatalf("the execution of the resolved turn reads %q", got)
	}
}

// The walk along the line of summaries refuses a session the store does not have, a line that leads back into itself and a line of more
// steps than ledgerChainCap, and follows a line of exactly the cap's sessions to its end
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
	refusedWith(t, err, fault.ReasonNotFound, "the line of a session the store does not have")
	a, b := authoritySession(t, st), authoritySession(t, st)
	continued(a, b)
	continued(b, a)
	_, err = ledgerChain(ctx, db, a)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a line of summaries that leads back into itself")
	line := []string{authoritySession(t, st)}
	for range ledgerChainCap - 1 {
		next := authoritySession(t, st)
		continued(line[len(line)-1], next)
		line = append(line, next)
	}
	if chain, err := ledgerChain(ctx, db, line[0]); err != nil || !slices.Equal(chain, line) {
		t.Fatalf("the line of %d sessions walked to %d sessions, %v", len(line), len(chain), err)
	}
	continued(line[len(line)-1], authoritySession(t, st))
	_, err = ledgerChain(ctx, db, line[0])
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a line of summaries longer than icebath follows")
}

// Recover counts only the inputs it marks: an ended epoch that left only a running execution is taken over with a count of zero, and the
// execution it marked unknown still holds the queue of its session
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
		t.Fatalf("the execution of the ended epoch reads %q", got)
	}
	admAdmit(t, l, admInput(epoch, session, "r1", "r1"), true)
	_, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "a claim behind an execution the recovery marked unknown")
}

// SettledResult checks the epoch before the row, even for a missing one, then the owner of the row. A turn still running answers with no
// result to its owner and nil to any other reader, a settled result reads back detached, a cancelled input answers nil, a retired copy
// keeps its result for either reader, and a turn of an earlier epoch of the process is another owner's
func TestLedgerSettledResultFencesTheEpochThenTheRowThenTheOwner(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	a := admAdmit(t, l, admInput(epoch, session, "a", "a"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	fence := claimed.Fence()
	for _, id := range []string{a.ID, "missing"} {
		_, err := l.SettledResult(ctx, id, &authority.Fence{Epoch: epoch + 7, Generation: fence.Generation})
		staleEpoch(t, err, "a result read under an epoch this process does not hold")
	}
	for _, owner := range []*authority.Fence{nil, &fence} {
		_, err := l.SettledResult(ctx, "missing", owner)
		refusedWith(t, err, fault.ReasonNotFound, "a result read of an input the ledger does not have")
	}
	if running, err := l.SettledResult(ctx, a.ID, &fence); err != nil || running == nil || running.Result != nil ||
		running.Admission.Status != authority.AdmissionStarted {
		t.Fatalf("the owner read of a running turn answered %+v, %v", running, err)
	}
	if running, err := l.SettledResult(ctx, a.ID, nil); err != nil || running != nil {
		t.Fatalf("a read of a running turn answered %+v, %v", running, err)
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
		t.Fatalf("the settled result reads %s", jsonx.Text(found.Result))
	}
	inner.Set("final_response", "mutated")
	again, err := l.SettledResult(ctx, a.ID, nil)
	if err != nil || again == nil || jsonx.Text(again.Result.Value("result").(*jsonx.Object).Value("final_response")) != "done" {
		t.Fatalf("a change to a read result reached the store: %+v, %v", again, err)
	}
	c := admAdmit(t, l, admInput(epoch, session, "c", "c"), true)
	if _, err := l.Cancel(ctx, epoch, c.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := l.SettledResult(ctx, c.ID, nil); err != nil || got != nil {
		t.Fatalf("the result read of a cancelled input answered %+v, %v", got, err)
	}
	fencedExec(t, st, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest, intent, outcome,
		owner_epoch, generation, result_json, retired_at) VALUES ('gone-1', 99, 'idem', 'local:p', 'deleted', 'd', 'queue', 'completed', ?, 3,
		'{"answer":42}', 60)`, int64(epoch))
	for _, owner := range []*authority.Fence{nil, {Epoch: epoch, Generation: 3}} {
		got, err := l.SettledResult(ctx, "gone-1", owner)
		if err != nil || got == nil || got.Admission.Seq != 99 || got.Admission.Status != authority.AdmissionTerminal || got.Admission.Retired.IsZero() ||
			!jsonx.Equal(got.Result.Value("answer"), 42) {
			t.Fatalf("the result read of a retired copy answered %+v, %v", got, err)
		}
	}
	newer := begunEpoch(t, st, "newer")
	_, err = l.SettledResult(ctx, a.ID, &authority.Fence{Epoch: newer, Generation: fence.Generation})
	refusedWith(t, err, fault.ReasonStaleGeneration, "the owner read of a turn of the earlier epoch")
}

// Every check of an input runs before the store is read, so an invalid input is invalid_params also under a stale epoch and writes
// nothing, and the stored intent is the one given
func TestLedgerAdmitChecksItsInputBeforeTheStore(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	for what, change := range map[string]func(in *authority.Input){
		"an empty principal":             func(in *authority.Input) { in.Principal = "" },
		"a principal of 1025 characters": func(in *authority.Input) { in.Principal = authority.Principal(strings.Repeat("p", 1025)) },
		"an empty session id":            func(in *authority.Input) { in.Session = "" },
		"an empty request id":            func(in *authority.Input) { in.Request = "" },
		"a payload that is a list":       func(in *authority.Input) { in.Payload = []any{} },
		"a payload with a NaN":           func(in *authority.Input) { in.Payload = map[string]any{"bad": math.NaN()} },
		"an intent outside the list":     func(in *authority.Input) { in.Intent = "later" },
	} {
		for _, at := range []authority.Epoch{epoch, epoch + 1} {
			in := admInput(at, session, "fresh", "x")
			change(&in)
			_, _, err := l.Admit(ctx, in)
			refusedWith(t, err, fault.ReasonInvalidParams, what)
		}
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("the refused inputs left %d rows", n)
	}
	for _, intent := range authority.Intents() {
		in := admInput(epoch, session, "intent-"+string(intent), "x")
		in.Intent = intent
		if row := admAdmit(t, l, in, true); row.Intent != intent {
			t.Fatalf("the input admitted with the intent %s reads %s", intent, row.Intent)
		}
	}
}

// A conflict over an admitted request id names the request id, live and retired alike. Once a delete moved a settled input to the
// tombstones and retired its session, an exact retry answers the tombstone without a write, another payload conflicts, another request
// id is not_found, the live reads no longer see the input while Get still does, and a later input takes a higher sequence number
func TestLedgerAnswersARetiredSessionFromItsTombstones(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	in := admInput(epoch, session, "r1", "r1")
	if got, err := l.RetiredReplay(ctx, in); got != nil || err != nil {
		t.Fatalf("the replay on a live session answered %+v, %v", got, err)
	}
	a := admAdmit(t, l, in, true)
	changed := in
	changed.Payload = map[string]any{"text": "changed"}
	_, _, err := l.Admit(ctx, changed)
	admConflict(t, err, "another payload for a live input")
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
		t.Fatalf("the retry on the retired session answered %+v, %v, %v", replayed, created, err)
	}
	if got, err := l.RetiredReplay(ctx, in); err != nil || got == nil || got.ID != a.ID {
		t.Fatalf("RetiredReplay() = %+v, %v", got, err)
	}
	_, _, err = l.Admit(ctx, changed)
	admConflict(t, err, "another payload for a retired input")
	_, err = l.RetiredReplay(ctx, changed)
	admConflict(t, err, "the replay of another payload for a retired input")
	fresh := in
	fresh.Request = "fresh"
	_, _, err = l.Admit(ctx, fresh)
	refusedWith(t, err, fault.ReasonNotFound, "a new request id on a retired session")
	_, err = l.RetiredReplay(ctx, fresh)
	refusedWith(t, err, fault.ReasonNotFound, "the replay of a request id the retired session never admitted")
	stale := in
	stale.Epoch = epoch + 1
	_, err = l.RetiredReplay(ctx, stale)
	staleEpoch(t, err, "a replay under an epoch this process does not hold")
	nobody := in
	nobody.Principal = ""
	_, err = l.RetiredReplay(ctx, nobody)
	refusedWith(t, err, fault.ReasonInvalidParams, "a replay without a principal")
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != count {
		t.Fatalf("the answers on the retired session wrote %d rows", n-count)
	}
	if found, err := l.Find(ctx, in.Principal, session, "r1"); err != nil || found != nil {
		t.Fatalf("Find() of a retired input = %+v, %v", found, err)
	}
	request := "r1"
	if got := admIDs(l.Match(ctx, authority.AdmissionFilter{Request: &request})); got != "" {
		t.Fatalf("the live match found %q", got)
	}
	if got, err := l.Get(ctx, a.ID); err != nil || got == nil || got.Seq != a.Seq || got.Status != authority.AdmissionTerminal ||
		got.Outcome != authority.OutcomeCompleted || got.Payload.Len() != 0 {
		t.Fatalf("Get() of a retired input = %+v, %v", got, err)
	}
	other := authoritySession(t, st)
	if later := admAdmit(t, l, admInput(epoch, other, "r2", "r2"), true); later.Seq <= a.Seq {
		t.Fatalf("a later input took the sequence number %d after the retired %d", later.Seq, a.Seq)
	}
}

// The gate comes before every extra of an input: a gated input is refused with the gate's reason where its extra would refuse with its
// own, and neither refusal writes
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
		{"a replacement of a started input", fault.ReasonAdmissionStarted, func(in *authority.Input) { in.Replaces = started.ID }},
		{"a supersede of a missing input", fault.ReasonStaleGeneration, func(in *authority.Input) { in.Supersedes = "absent" }},
		{"an API request id another session spent", fault.ReasonAdmissionConflict, func(in *authority.Input) {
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
		t.Fatalf("the refused inputs wrote %d rows", n-count)
	}
	if got := admStatus(t, st, started.ID); got != "started:" {
		t.Fatalf("the started input reads %q after the refusals", got)
	}
}

// A rehome onto the session the inputs are already on moves each of the two sessions forward, as upstream does, and keeps the exact
// retries. A nil list of statuses matches any status and an empty one matches none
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
		t.Fatalf("the rehome onto its own session left the revision at %d", revision)
	}
	if replay := admAdmit(t, l, admInput(epoch, session, "a", "a"), false); replay.ID != a.ID || replay.Seq != a.Seq {
		t.Fatalf("the retry after the rehome answered %+v", replay)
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

// Match combines its filters, returns every session's row for one sender and request id in sequence order and nothing for a value no row
// has; List of a session with no rows is empty; Latest takes the newest row by sequence number of any status whose payload has the marker
// at its top level, and ignores another session's rows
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
		t.Fatalf("the list of a session with no rows is %q", got)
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

// Each store file keeps its own ledger: an epoch of one store is stale in another that began none, and the same identity admits apart
// in each, where a claim in one leaves the other's input queued
func TestLedgerKeepsEachStoreApart(t *testing.T) {
	t.Parallel()
	here, l, epoch, session := admOpen(t)
	ctx := t.Context()
	there, _ := openTestStore(t, t.TempDir())
	elsewhere := ledger{there}
	away := authoritySession(t, there)
	_, _, err := elsewhere.Admit(ctx, admInput(epoch, away, "r1", "x"))
	staleEpoch(t, err, "an admission under the epoch of another store")
	theirs := begunEpoch(t, there, "there")
	mine := admAdmit(t, l, admInput(epoch, session, "r1", "x"), true)
	row := admAdmit(t, elsewhere, admInput(theirs, away, "r1", "x"), true)
	if got, err := elsewhere.Get(ctx, mine.ID); err != nil || got != nil && got.ID != row.ID {
		t.Fatalf("the other store reads this store's input as %+v, %v", got, err)
	}
	admClaim(t, elsewhere, theirs, away, row.ID)
	if got := admStatus(t, here, mine.ID); got != "queued:" {
		t.Fatalf("a claim in the other store left this input %q", got)
	}
}

// The ledger outlives the process that wrote it: after that process ended, the next one reads the settled input and its result as they
// were, an exact retry answers it, another payload conflicts, the queue holds the input that waited, and the next claim takes the next
// generation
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
		t.Fatalf("the settled input reads %+v, %v after its process ended, want %+v", got, err, settled)
	}
	if replay := admAdmit(t, l, admInput(epoch, session, "r1", "x"), false); replay.ID != a.ID || replay.Status != authority.AdmissionTerminal {
		t.Fatalf("the retry after the process ended answered %+v", replay)
	}
	_, _, err = l.Admit(ctx, admInput(epoch, session, "r1", "changed"))
	admConflict(t, err, "another payload after the process ended")
	if got := admIDs(l.List(ctx, session, true)); got != b.ID {
		t.Fatalf("the queue holds %q after the process ended", got)
	}
	if next := admClaim(t, l, epoch, session, b.ID); next.Generation != claimed.Generation+1 {
		t.Fatalf("the next claim took generation %d after %d", next.Generation, claimed.Generation)
	}
	if found, err := l.SettledResult(ctx, a.ID, nil); err != nil || found == nil || !jsonx.Equal(found.Result.Value("answer"), 42) {
		t.Fatalf("the settled result reads %+v, %v after the process ended", found, err)
	}
}

// A result list is read the way Python's dict() reads it: pairs given as lists, texts of two characters or objects of two keys, a later
// equal key replacing the value, keys that are not texts written as JSON writes them. Anything else is refused as invalid_params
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
		{[]any{[]any{nil, "none"}}, `{"null":"none"}`},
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
		refusedWith(t, err, fault.ReasonInvalidParams, fmt.Sprintf("the result %#v", bad))
	}
}

// The image check of the API compaction reads base64 the way the upstream decoder reads it: padded text of the alphabet alone, with the
// bits a last group leaves over read whatever they are. A compacted payload always has the text key, null when the input had none, and a
// Responses input keeps its history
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
		t.Fatalf("the compacted payload of an input without text has text %v, %v", text, held)
	}
	if kept, held := untexted.Value("api_turn_v1").(*jsonx.Object).Get("history"); !held || kept != nil {
		t.Fatalf("the compacted payload keeps the history %v, %v", kept, held)
	}
	texted := compactAPIPayload(jsonx.NewObject("text", "plain", "api_turn_v1", history()), "chat:2")
	if text := texted.Value("text"); text != "plain" {
		t.Fatalf("the compacted payload changed its text to %v", text)
	}
	if kept := compactAPIPayload(jsonx.NewObject("api_turn_v1", history()), "responses:1"); kept != nil {
		t.Fatalf("a Responses input lost its history: %v", kept)
	}
}

// The next process's epoch takes over the turn of a process that ended: the started input reads unknown, a recovery finds nothing left
// to mark, a claim on its session is refused unknown_execution, a settlement under the ended epoch is stale_epoch, a queued input of
// another sender still cancels, and the pending list holds only the unknown turn (upstream test_runtime_admission.py
// test_admission_retry_claim_and_restart_are_fenced, the restart half; the takeover marks the turn when the epoch begins, design 1.5)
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
		t.Fatalf("the replacement began the epoch %d after %d", epoch, dead)
	}
	l := ledger{st}
	if marked, err := l.Recover(ctx, epoch); err != nil || marked != 0 {
		t.Fatalf("Recover() after the takeover = %d, %v", marked, err)
	}
	if got := admStatus(t, st, second.ID); got != "unknown:" {
		t.Fatalf("the turn of the ended process reads %q", got)
	}
	_, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{})
	refusedWith(t, err, fault.ReasonUnknownExecution, "a claim behind the turn of the ended process")
	_, err = l.Settle(ctx, running.Fence(), second.ID, authority.OutcomeCompleted, nil, nil, nil)
	staleEpoch(t, err, "a settlement under the epoch of the ended process")
	if cancelled, err := l.Cancel(ctx, epoch, third.ID); err != nil || cancelled.Outcome != authority.OutcomeCancelled {
		t.Fatalf("Cancel() of the queued input = %+v, %v", cancelled, err)
	}
	if got := admIDs(l.List(ctx, session, true)); got != second.ID {
		t.Fatalf("the pending inputs are %q, want the unknown turn %s", got, second.ID)
	}
}

// A failure of SQLite inside the admission write answers that failure and leaves no row, and one inside the claim leaves the session at
// its generation and the input queued, so neither is acknowledged in part, and the next try without the failure lands whole (upstream
// test_runtime_admission.py test_sqlite_failure_never_acknowledges_or_partially_claims; the wait out of another process's lock is the
// write ladder's, which write_test.go pins)
func TestLedgerSQLiteFailureLeavesNothingAcknowledged(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	in := admInput(epoch, session, "one", "hello")
	fencedExec(t, st, `CREATE TRIGGER refuse_admission BEFORE INSERT ON admissions BEGIN SELECT RAISE(ABORT, 'admission fixture'); END`)
	if _, _, err := l.Admit(ctx, in); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("an admission whose insert failed answered %v, want the permanent store failure", err)
	}
	if got := admIDs(l.List(ctx, session, false)); got != "" {
		t.Fatalf("the failed admission left the rows %q", got)
	}
	fencedExec(t, st, `DROP TRIGGER refuse_admission`)
	row := admAdmit(t, l, in, true)
	fencedExec(t, st, `CREATE TRIGGER refuse_claim BEFORE UPDATE ON admissions BEGIN SELECT RAISE(ABORT, 'claim fixture'); END`)
	if _, _, err := l.Claim(ctx, epoch, session, nil, authority.QueueHead{}); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a claim whose update failed answered %v, want the permanent store failure", err)
	}
	if generation := admNumber(t, st, `SELECT runtime_generation FROM sessions WHERE id = ?`, session); generation != 0 {
		t.Fatalf("the failed claim left the session at generation %d", generation)
	}
	if got := admStatus(t, st, row.ID); got != "queued:" {
		t.Fatalf("the failed claim left the input %q", got)
	}
	fencedExec(t, st, `DROP TRIGGER refuse_claim`)
	if claimed := admClaim(t, l, epoch, session, row.ID); claimed.Generation != 1 {
		t.Fatalf("the claim after the failure took generation %d", claimed.Generation)
	}
}

// A payload with a lone surrogate is stored as valid UTF-8 with the surrogate escaped, keeps its exact retry through a rehome, and answers
// one identity for a split surrogate pair and its character, while the replacement character in place of the lone surrogate is another
// input. The compaction of a settled API input rewrites such a payload and keeps the surrogate (upstream test_runtime_admission.py
// test_a_lone_surrogate_in_an_admission_payload_survives_rehome_and_compaction)
func TestLedgerKeepsALoneSurrogateThroughRehomeAndCompaction(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	lone := "truncated byte \xed\xb3\x83; explicit pair "
	split, joined := lone+"\xed\xa0\xbc\xed\xbe\xae", lone+"\xf0\x9f\x8e\xae"
	in := admInput(epoch, session, "surrogate", split)
	first := admAdmit(t, l, in, true)
	if moved, err := l.RehomeQueued(ctx, epoch, session, other, "local:"); err != nil || !slices.Equal(moved, []string{first.ID}) {
		t.Fatalf("RehomeQueued() = %v, %v", moved, err)
	}
	in.Session = other
	for _, again := range []authority.Input{in, admInput(epoch, other, "surrogate", joined)} {
		if replay := admAdmit(t, l, again, false); replay.ID != first.ID {
			t.Fatalf("the retry on the new session answered %+v, want the row %s", replay, first.ID)
		}
	}
	_, _, err := l.Admit(ctx, admInput(epoch, other, "surrogate", "truncated byte \xef\xbf\xbd; explicit pair \xf0\x9f\x8e\xae"))
	admConflict(t, err, "the replacement character in place of the lone surrogate")
	raw := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, first.ID)
	if stored, err := storedPayload(raw); !utf8.ValidString(raw) || err != nil || stored.Value("text") != joined {
		t.Fatalf("the stored payload is %q, want valid UTF-8 that reads back as %q", raw, joined)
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
		t.Fatalf("the compacted payload is %v, %v, want the text %q and a null history", compacted, err, joined)
	}
}

// A settled result and a captured result committed by the resolution of an unknown turn are stored as valid UTF-8 in which a split
// surrogate pair joins into its character and only a lone surrogate becomes the replacement character (upstream test_runtime_admission.py
// test_settlement_and_captured_recovery_sanitize_only_unpaired_surrogates)
func TestLedgerStoresResultsWithOnlyLoneSurrogatesReplaced(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	note := "truncated byte \xed\xb3\x83; explicit pair \xed\xa0\xbc\xed\xbe\xae"
	want := "truncated byte " + string(utf8.RuneError) + "; explicit pair \xf0\x9f\x8e\xae"
	stored := func(id, what string) {
		t.Helper()
		raw := fencedText(t, st, `SELECT result_json FROM admissions WHERE admission_id = ?`, id)
		found, err := l.SettledResult(ctx, id, nil)
		if !utf8.ValidString(raw) || err != nil || found == nil || found.Result.Value("note") != want {
			t.Fatalf("%s is stored as %q and reads back as %+v, %v, want the note %q", what, raw, found, err, want)
		}
	}
	a := admAdmit(t, l, admInput(epoch, session, "settle", "hello"), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	if _, err := l.Settle(ctx, claimed.Fence(), a.ID, authority.OutcomeCompleted, map[string]any{"note": note}, nil, nil); err != nil {
		t.Fatal(err)
	}
	stored(a.ID, "the settled result")
	b := admAdmit(t, l, admInput(epoch, session, "recover", "hello again"), true)
	second := admClaim(t, l, epoch, session, b.ID)
	if _, err := l.MarkUnknown(ctx, second.Fence(), b.ID, nil); err != nil {
		t.Fatal(err)
	}
	resolved, err := l.ResolveUnknown(ctx, epoch, b.ID, second.Generation, "", &authority.CapturedResult{Outcome: authority.OutcomeCompleted,
		Result: map[string]any{"note": note}})
	if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeCompleted {
		t.Fatalf("ResolveUnknown() with the captured result = %+v, %v", resolved, err)
	}
	stored(b.ID, "the captured result")
}
