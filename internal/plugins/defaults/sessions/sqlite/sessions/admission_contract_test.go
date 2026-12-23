package sessions

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Admission contract tests covering gate ordering, refusal atomicity, replacement/supersede/fold
// semantics, and retry transcript rewrites.

// contractPending returns the pending request IDs for the session in queue order.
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

// contractRevision returns the session runtime revision.
func contractRevision(t *testing.T, st *store, session string) int64 {
	t.Helper()
	return admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// A gate refusal returns its reason, field, and detail without writing rows, running extras,
// canceling replacement targets, or advancing the session revision.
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
		t.Fatalf("gated admission returned %v, want runtime_draining refusal on owner with detail", err)
	}
	if got := admStatus(t, st, first.ID); got != "queued:" {
		t.Fatalf("replacement target status = %q, want queued:", got)
	}
	if found, err := l.Find(ctx, "local:p", session, "r1"); err != nil || found != nil {
		t.Fatalf("Find(r1) = %+v, %v, want nil", found, err)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 1 {
		t.Fatalf("admissions row count = %d after refusal, want 1", n)
	}
	if got := contractRevision(t, st, session); got != revision {
		t.Fatalf("refused admission changed session revision from %d to %d", revision, got)
	}
}

// Queue cap is checked before the gate, and exact replays bypass both.
func TestAdmissionContractQueueCapComesBeforeTheGate(t *testing.T) {
	t.Parallel()
	_, l, epoch, session := admOpen(t)
	ctx := t.Context()
	gate := authority.GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}.Gate()
	first := admAdmit(t, l, admInput(epoch, session, "r0", "r0"), true)
	replay := admInput(epoch, session, "r0", "r0")
	replay.Gate = gate
	if again := admAdmit(t, l, replay, false); again.ID != first.ID {
		t.Fatalf("gated exact replay returned %s, want %s", again.ID, first.ID)
	}
	gated := admInput(epoch, session, "r1", "r1")
	gated.Gate = gate
	_, _, err := l.Admit(ctx, gated)
	refusedWith(t, err, "runtime_draining", "gated input on queue with capacity")
	for n := 1; n < authority.QueueMax; n++ {
		request := fmt.Sprintf("r%d", n)
		admAdmit(t, l, admInput(epoch, session, request, request), true)
	}
	overflow := admInput(epoch, session, "overflow", "overflow")
	overflow.Gate = gate
	_, _, err = l.Admit(ctx, overflow)
	refusedWith(t, err, fault.ReasonQueueFull, "gated input on full queue")
	if pending := contractPending(t, l, session); len(pending) != authority.QueueMax {
		t.Fatalf("pending inputs = %d, want %d", len(pending), authority.QueueMax)
	}
	if got := admAdmit(t, l, replay, false); got.ID != first.ID {
		t.Fatalf("gated exact replay on full queue returned %s, want %s", got.ID, first.ID)
	}
}

// Replacement cancels the queued target and binds to its ID. Replays must match that target,
// and replacing a running input fails with admission_started.
func TestAdmissionContractReplacementOfTheRunningInputIsRefused(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	old := admAdmit(t, l, admInput(epoch, session, "tick-1", "tick-1"), true)
	replacing := admInput(epoch, session, "tick-2", "tick-2")
	replacing.Replaces = old.ID
	fresh := admAdmit(t, l, replacing, true)
	if got := admStatus(t, st, old.ID); got != "terminal:cancelled" {
		t.Fatalf("replaced input status = %q, want terminal:cancelled", got)
	}
	if again := admAdmit(t, l, replacing, false); again.ID != fresh.ID {
		t.Fatalf("replacement exact replay returned %s, want %s", again.ID, fresh.ID)
	}
	misnamed := replacing
	misnamed.Replaces = "someone-else"
	_, _, err := l.Admit(ctx, misnamed)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "replay specifying a different replacement target")
	claimed := admClaim(t, l, epoch, session, fresh.ID)
	late := admInput(epoch, session, "tick-3", "tick-3")
	late.Replaces = claimed.ID
	_, _, err = l.Admit(ctx, late)
	refusedWith(t, err, fault.ReasonAdmissionStarted, "replacement of running input")
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"tick-2"}) {
		t.Fatalf("pending inputs = %v, want [tick-2]", pending)
	}
	if got := admStatus(t, st, claimed.ID); got != "started:" {
		t.Fatalf("running input status = %q after refused replacement, want started:", got)
	}
}

// Supersede only cancels a queued input in the same session. Targeting another session fails with stale_generation.
func TestAdmissionContractSupersedeTakesItsOwnSessionOnly(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	other := authoritySession(t, st)
	elsewhere := admAdmit(t, l, admInput(epoch, other, "tick", "tick"), true)
	stray := admInput(epoch, session, "tick-new", "tick-new")
	stray.Supersedes = elsewhere.ID
	_, _, err := l.Admit(ctx, stray)
	refusedWith(t, err, fault.ReasonStaleGeneration, "supersede targeting another session")
	if got := admStatus(t, st, elsewhere.ID); got != "queued:" {
		t.Fatalf("other session input status = %q, want queued:", got)
	}
	tick := admAdmit(t, l, admInput(epoch, session, "tick", "tick"), true)
	superseding := admInput(epoch, session, "tick-new", "tick-new")
	superseding.Supersedes = tick.ID
	fresh := admAdmit(t, l, superseding, true)
	if got := admStatus(t, st, tick.ID); got != "terminal:cancelled" {
		t.Fatalf("superseded input status = %q, want terminal:cancelled", got)
	}
	rows, err := l.List(ctx, session, true)
	if err != nil || len(rows) != 1 || rows[0].ID != fresh.ID {
		t.Fatalf("pending inputs = %+v, %v, want only superseding input", rows, err)
	}
}

// Fold absorbs the tail queued completion unless unskipped queued inputs follow it.
// Folded rows strip their automation identities, and exact replays do not re-run the fold.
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
	refusedWith(t, err, fault.ReasonStaleGeneration, "fold with unskipped queued input behind target")
	if got := admStatus(t, st, done.ID); got != "queued:" {
		t.Fatalf("target completion status = %q, want queued:", got)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE request_id = 'batch-1'`); n != 0 {
		t.Fatalf("refused fold wrote %d rows, want 0", n)
	}
	fold := &authority.QueuedFold{Admission: done.ID, Skip: []string{tick.ID}}
	batch := admAdmit(t, l, completion("batch-1", fold), true)
	if got := admStatus(t, st, done.ID); got != "terminal:cancelled" {
		t.Fatalf("folded completion status = %q, want terminal:cancelled", got)
	}
	want := fmt.Sprintf(`{"local_automation_v1":{"owner":%q},"text":%q}`, session, ledgerFolded)
	if got := fencedText(t, st, `SELECT payload_json FROM admissions WHERE admission_id = ?`, done.ID); got != want {
		t.Fatalf("folded completion payload = %s, want %s", got, want)
	}
	if again := admAdmit(t, l, completion("batch-1", fold), false); again.ID != batch.ID {
		t.Fatalf("batch exact replay returned %s, want %s", again.ID, batch.ID)
	}
	_, _, err = l.Admit(ctx, completion("batch-2", &authority.QueuedFold{Admission: done.ID, Skip: []string{tick.ID, batch.ID}}))
	refusedWith(t, err, fault.ReasonStaleGeneration, "fold targeting non-queued completion")
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"tick-1", "batch-1"}) {
		t.Fatalf("pending inputs = %v, want [tick-1 batch-1]", pending)
	}
}

// Stale or gated /retry rewrites refuse the admission without altering the transcript.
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
		t.Fatalf("stale active replace returned %v, want RetryRewriteRefused", err)
	}
	gated := admInput(epoch, session, "retry-3", "first")
	gated.Gate = authority.GateRefusal{Reason: "runtime_draining"}.Gate()
	gated.Rewrite = authority.ActiveReplace{Session: session, Active: before}
	_, _, err := l.Admit(ctx, gated)
	refusedWith(t, err, "runtime_draining", "gated /retry")
	if got := admActive(t, st, session); !slices.Equal(got, before) || admTail(t, st, session) != "assistant::later" {
		t.Fatalf("refused rewrites altered transcript to %v ending %q, want %v", got, admTail(t, st, session), before)
	}
	target := before[len(before)-1]
	rewind := admInput(epoch, session, "retry-4", "later")
	rewind.Rewrite = authority.CarrierRewind{Session: session, Row: target, Active: []int64{target + 1}, Content: "later"}
	if _, _, err := l.Admit(ctx, rewind); !errors.As(err, &refused) || refused.Session != session {
		t.Fatalf("stale carrier rewind returned %v, want RetryRewriteRefused", err)
	}
	if got := admActive(t, st, session); !slices.Equal(got, before) {
		t.Fatalf("refused rewind altered active transcript to %v, want %v", got, before)
	}
	if pending := contractPending(t, l, session); !slices.Equal(pending, []string{"retry"}) {
		t.Fatalf("pending inputs = %v, want [retry]", pending)
	}
}

// Gate refusal happens before the hosted membership check acquires a guard reference, and exact replays skip the check.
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
	refusedWith(t, err, "runtime_draining", "gated input from revoked room member")
	if guard.held != 1 || guard.released != 1 {
		t.Fatalf("member guard acquired=%d released=%d, want 1 and 1 before gated input", guard.held, guard.released)
	}
	if again := admAdmit(t, l, hosted, false); again.ID != first.ID || guard.held != 1 {
		t.Fatalf("exact replay returned %s after %d acquisitions, want %s with 1", again.ID, guard.held, first.ID)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions`); n != 1 {
		t.Fatalf("admissions row count = %d, want 1", n)
	}
}
