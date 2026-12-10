package sessions

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The cases of upstream's admission contract for the extras an admission runs (tests/contracts/authority/test_admission_extras_contract.py
// and test_admission_hosted_contract.py) that the ledger tests of admissions_test.go leave out: what a refused admission leaves behind,
// the order of the gate against the queue cap and the member check, and each extra against a row that is not where it expects it

// contractPending returns the request ids of the pending inputs of the session, in queue order
func contractPending(t *testing.T, l authority.Admissions, session string) []string {
	t.Helper()
	rows, err := l.List(t.Context(), session, true)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.Request
	}
	return ids
}

// contractRevision returns the runtime revision of the session
func contractRevision(t *testing.T, st *store, session string) int64 {
	t.Helper()
	return admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// A gate refusal comes back with its reason, field and detail and writes nothing: no row, none of the extras after it, so the queued input
// it was to replace stays queued, and no move of the session revision (upstream test_a_gate_refusal_raises_and_writes_nothing)
func TestAdmissionContractGateRefusalWritesNothing(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	first := admAdmit(t, l, admInput(epoch, session, "r0", "r0"), true)
	revision := contractRevision(t, st, session)
	in := admInput(epoch, session, "r1", "r1")
	in.Gate = authority.GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}.Gate()
	in.Replaces = first.ID
	_, _, err := l.Admit(ctx, in)
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != "runtime_draining" || refusal.Field != "owner" || refusal.Detail != "drain started" {
		t.Fatalf("the gated admission answered %v, want the runtime_draining refusal on owner with its detail", err)
	}
	if got := admStatus(t, st, first.ID); got != "queued:" {
		t.Fatalf("the input the refused admission was to replace reads %q", got)
	}
	if found, err := l.Find(ctx, "local:p", session, "r1"); err != nil || found != nil {
		t.Fatalf("Find(r1) = %+v, %v, want no row", found, err)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 1 {
		t.Fatalf("the ledger holds %d rows after the refusal, want 1", n)
	}
	if got := contractRevision(t, st, session); got != revision {
		t.Fatalf("the refused admission moved the session revision from %d to %d", revision, got)
	}
}

// The queue cap comes before the gate: a gated input to a full queue is queue_full, while an exact replay passes both (upstream
// test_gate_runs_after_the_replay_and_the_queue_cap)
func TestAdmissionContractQueueCapComesBeforeTheGate(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	ctx := t.Context()
	gate := authority.GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}.Gate()
	first := admAdmit(t, l, admInput(epoch, session, "r0", "r0"), true)
	replay := admInput(epoch, session, "r0", "r0")
	replay.Gate = gate
	if again := admAdmit(t, l, replay, false); again.ID != first.ID {
		t.Fatalf("the gated exact replay answered %s, want %s", again.ID, first.ID)
	}
	gated := admInput(epoch, session, "r1", "r1")
	gated.Gate = gate
	_, _, err := l.Admit(ctx, gated)
	refusedWith(t, err, "runtime_draining", "a gated input to a queue with room")
	for n := 1; n < authority.QueueMax; n++ {
		request := fmt.Sprintf("r%d", n)
		admAdmit(t, l, admInput(epoch, session, request, request), true)
	}
	overflow := admInput(epoch, session, "overflow", "overflow")
	overflow.Gate = gate
	_, _, err = l.Admit(ctx, overflow)
	refusedWith(t, err, fault.ReasonQueueFull, "a gated input to a full queue")
	if pending := contractPending(t, l, session); len(pending) != authority.QueueMax {
		t.Fatalf("%d inputs wait, want %d", len(pending), authority.QueueMax)
	}
	if got := admAdmit(t, l, replay, false); got.ID != first.ID {
		t.Fatalf("the gated exact replay to a full queue answered %s, want %s", got.ID, first.ID)
	}
}

// A replacement cancels the queued input and binds itself to it: its exact replay answers only while it names that input, and a
// replacement of the running input is admission_started (upstream test_replaces_cancels_the_queued_row_and_binds_the_replay)
func TestAdmissionContractReplacementOfTheRunningInputIsRefused(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	old := admAdmit(t, l, admInput(epoch, session, "tick-1", "tick-1"), true)
	replacing := admInput(epoch, session, "tick-2", "tick-2")
	replacing.Replaces = old.ID
	fresh := admAdmit(t, l, replacing, true)
	if got := admStatus(t, st, old.ID); got != "terminal:cancelled" {
		t.Fatalf("the replaced input reads %q", got)
	}
	if again := admAdmit(t, l, replacing, false); again.ID != fresh.ID {
		t.Fatalf("the exact replay of the replacement answered %s, want %s", again.ID, fresh.ID)
	}
	misnamed := replacing
	misnamed.Replaces = "someone-else"
	_, _, err := l.Admit(ctx, misnamed)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "a replay that names another replaced input")
	claimed := admClaim(t, l, epoch, session, fresh.ID)
	late := admInput(epoch, session, "tick-3", "tick-3")
	late.Replaces = claimed.ID
	_, _, err = l.Admit(ctx, late)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "a replacement of the running input")
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"tick-2"}) {
		t.Fatalf("the pending inputs are %v, want tick-2 alone", pending)
	}
	if got := admStatus(t, st, claimed.ID); got != "started:" {
		t.Fatalf("the running input reads %q after the refused replacement", got)
	}
}

// A supersede takes the queued input of its own session only: one queued on another session is stale_generation and stays queued
// (upstream test_supersedes_requires_the_queued_row_on_this_target)
func TestAdmissionContractSupersedeTakesItsOwnSessionOnly(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	elsewhere := admAdmit(t, l, admInput(epoch, other, "tick", "tick"), true)
	stray := admInput(epoch, session, "tick-new", "tick-new")
	stray.Supersedes = elsewhere.ID
	_, _, err := l.Admit(ctx, stray)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a supersede of an input queued on another session")
	if got := admStatus(t, st, elsewhere.ID); got != "queued:" {
		t.Fatalf("the input of the other session reads %q", got)
	}
	tick := admAdmit(t, l, admInput(epoch, session, "tick", "tick"), true)
	superseding := admInput(epoch, session, "tick-new", "tick-new")
	superseding.Supersedes = tick.ID
	fresh := admAdmit(t, l, superseding, true)
	if got := admStatus(t, st, tick.ID); got != "terminal:cancelled" {
		t.Fatalf("the superseded input reads %q", got)
	}
	rows, err := l.List(ctx, session, true)
	if err != nil || len(rows) != 1 || rows[0].ID != fresh.ID {
		t.Fatalf("the pending inputs are %+v, %v, want the superseding input alone", rows, err)
	}
}

// A fold takes the queued completion at the tail of the queue, but for the inputs it skips: a later queued input it does not skip refuses
// it as stale_generation and writes nothing, the folded completion keeps only its own identity, an exact replay runs no fold, and a fold
// of a completion that left the queue is stale_generation (upstream test_a_fold_absorbs_the_queued_tail_completion_and_keeps_only_its_identity)
func TestAdmissionContractFoldKeepsOnlyTheFoldedIdentity(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	completion := func(request string, fold *authority.QueuedFold) authority.Input {
		in := admInput(epoch, session, request, request)
		in.Payload = map[string]any{"text": request, "local_automation_v1": map[string]any{"owner": session,
			"identities": []any{[]any{"completion", request}}}}
		in.Fold = fold
		return in
	}
	done := admAdmit(t, l, completion("done-1", nil), true)
	tick := admAdmit(t, l, completion("tick-1", nil), true)
	_, _, err := l.Admit(ctx, completion("batch-1", &authority.QueuedFold{Admission: done.ID}))
	refusedWith(t, err, fault.ReasonStaleGeneration, "a fold with a queued input behind the completion it does not skip")
	if got := admStatus(t, st, done.ID); got != "queued:" {
		t.Fatalf("the completion the refused fold named reads %q", got)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = 'batch-1'`); n != 0 {
		t.Fatalf("the refused fold left %d rows", n)
	}
	fold := &authority.QueuedFold{Admission: done.ID, Skip: []string{tick.ID}}
	batch := admAdmit(t, l, completion("batch-1", fold), true)
	if got := admStatus(t, st, done.ID); got != "terminal:cancelled" {
		t.Fatalf("the folded completion reads %q", got)
	}
	want := fmt.Sprintf(`{"local_automation_v1":{"owner":%q},"text":%q}`, session, ledgerFolded)
	if got := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, done.ID); got != want {
		t.Fatalf("the folded completion keeps %s, want %s", got, want)
	}
	if again := admAdmit(t, l, completion("batch-1", fold), false); again.ID != batch.ID {
		t.Fatalf("the exact replay of the batch answered %s, want %s", again.ID, batch.ID)
	}
	_, _, err = l.Admit(ctx, completion("batch-2", &authority.QueuedFold{Admission: done.ID, Skip: []string{tick.ID, batch.ID}}))
	refusedWith(t, err, fault.ReasonStaleGeneration, "a fold of a completion that left the queue")
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"tick-1", "batch-1"}) {
		t.Fatalf("the pending inputs are %v, want tick-1 and batch-1", pending)
	}
}

// A /retry whose transcript moved since the plan is refused with the rewrite and the admission, and leaves the transcript as it was, and
// the gate refuses before the rewrite runs (upstream test_active_replace_rewrites_the_transcript_inside_the_admission and
// test_carrier_rewind_on_a_moved_transcript_is_refused)
func TestAdmissionContractRefusedRetryLeavesTheTranscript(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer"})
	planned := admActive(t, st, session)
	replace := admInput(epoch, session, "retry", "first")
	replace.Rewrite = authority.ActiveReplace{Session: session, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "first"}},
		Active: planned}
	admAdmit(t, l, replace, true)
	admWritten(t, st, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "later"})
	before := admActive(t, st, session)
	var refused *authority.RetryRewriteRefused
	stale := admInput(epoch, session, "retry-2", "first")
	stale.Rewrite = authority.ActiveReplace{Session: session, Active: planned}
	if _, _, err := l.Admit(ctx, stale); !errors.As(err, &refused) {
		t.Fatalf("a replace of a moved transcript answered %v", err)
	}
	gated := admInput(epoch, session, "retry-3", "first")
	gated.Gate = authority.GateRefusal{Reason: "runtime_draining"}.Gate()
	gated.Rewrite = authority.ActiveReplace{Session: session, Active: before}
	_, _, err := l.Admit(ctx, gated)
	refusedWith(t, err, "runtime_draining", "a gated /retry")
	if got := admActive(t, st, session); !slices.Equal(got, before) || admTail(t, st, session) != "assistant::later" {
		t.Fatalf("the refused rewrites left the active transcript %v ending %q, want %v", got, admTail(t, st, session), before)
	}
	target := before[len(before)-1]
	rewind := admInput(epoch, session, "retry-4", "later")
	rewind.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: []int64{target + 1}, Content: "later"}
	if _, _, err := l.Admit(ctx, rewind); !errors.As(err, &refused) || refused.Session != session {
		t.Fatalf("a rewind of a moved transcript answered %v", err)
	}
	if got := admActive(t, st, session); !slices.Equal(got, before) {
		t.Fatalf("the refused rewind left the active transcript %v, want %v", got, before)
	}
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"retry"}) {
		t.Fatalf("the pending inputs are %v, want retry alone", pending)
	}
}

// The gate refuses a hosted input before the member check holds the room, and an exact replay passes the member check (upstream
// test_hosted_admission_runs_the_member_check)
func TestAdmissionContractGateComesBeforeTheMemberCheck(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	guard := &admGuard{}
	hosted := admInput(epoch, session, "hosted:room:1", "from a member")
	hosted.Hosted = guard
	first := admAdmit(t, l, hosted, true)
	guard.refuse = true
	gated := admInput(epoch, session, "hosted:room:3", "from a revoked member")
	gated.Hosted = guard
	gated.Gate = authority.GateRefusal{Reason: "runtime_draining"}.Gate()
	_, _, err := l.Admit(ctx, gated)
	refusedWith(t, err, "runtime_draining", "a gated input of a member the room refuses")
	if guard.held != 1 || guard.released != 1 {
		t.Fatalf("the member check held %d times and let go %d times, want once each, before the gated input", guard.held, guard.released)
	}
	if again := admAdmit(t, l, hosted, false); again.ID != first.ID || guard.held != 1 {
		t.Fatalf("the exact replay answered %s after %d holds, want %s without a hold", again.ID, guard.held, first.ID)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 1 {
		t.Fatalf("the ledger holds %d rows, want 1", n)
	}
}
