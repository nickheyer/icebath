package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// settledT0 is the base settlement timestamp (seconds) for compaction tests, and settledDay is one day in seconds.
const (
	settledT0  = 1_800_000_000.0
	settledDay = 86400.0
)

// settledInput admits, claims, and settles request on session with transcript copies in its result at timestamp at.
func settledInput(t *testing.T, st *store, l authority.Admissions, epoch authority.Epoch, session, request string, at float64) string {
	t.Helper()
	asked, reply, bulk := "ask "+request, "reply to "+request, strings.Repeat("weighing ", 40)
	a := admAdmit(t, l, admInput(epoch, session, request, asked), true)
	claimed := admClaim(t, l, epoch, session, a.ID)
	result := map[string]any{
		"result": map[string]any{"final_response": reply, "completed": true, "last_reasoning": bulk, "messages": []any{
			map[string]any{"role": "user", "content": asked, "api_content": asked + " with context"},
			map[string]any{"role": "assistant", "content": nil, "reasoning": bulk},
			map[string]any{"role": "assistant", "content": reply},
		}},
		"usage":         map[string]any{"input_tokens": 7, "output_tokens": 3},
		"session_usage": map[string]any{"input_tokens": 70},
	}
	if _, err := l.Settle(t.Context(), claimed.Fence(), a.ID, authority.OutcomeCompleted, result, nil, nil); err != nil {
		t.Fatalf("Settle(%s): %v", request, err)
	}
	fencedExec(t, st, `UPDATE admissions SET settled_at = ? WHERE admission_id = ?`, at, a.ID)
	return a.ID
}

// settledStored returns result_json for admission id.
func settledStored(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT result_json FROM admissions WHERE admission_id = ?`, id)
}

// settledCompact reports whether admission id's result_json has an empty messages array and no transcript-copy keys.
func settledCompact(t *testing.T, st *store, id string) bool {
	t.Helper()
	result, err := loadResult(settledStored(t, st, id))
	if err != nil {
		t.Fatalf("loadResult(%s): %v", id, err)
	}
	inner, _ := result.Value("result").(*jsonx.Object)
	messages, ok := inner.Value("messages").([]any)
	if !ok || len(messages) > 0 {
		return false
	}
	for _, key := range []string{"last_reasoning", "tools", "_turn_user_row"} {
		if _, held := inner.Get(key); held {
			return false
		}
	}
	return true
}

// settledVisited reports whether admission id has compacted=1.
func settledVisited(t *testing.T, st *store, id string) bool {
	t.Helper()
	return fencedText(t, st, `SELECT compacted FROM admissions WHERE admission_id = ?`, id) == "1"
}

// settledPass runs compactPass as of timestamp at with the given row and char bounds.
func settledPass(t *testing.T, st *store, at float64, rows int, chars int64) int {
	t.Helper()
	n, err := st.compactPass(t.Context(), at-authority.RetryHorizon.Seconds(), rows, chars)
	if err != nil {
		t.Fatalf("compactPass(%.0f): %v", at, err)
	}
	return n
}

// settledDrained asserts that a pass at timestamp at performs one read, zero writes, and zero compactions.
func settledDrained(t *testing.T, st *store, at float64) {
	t.Helper()
	reads := budgetOf(st.path)
	before, read := st.writes.Load(), reads.stats().Reads
	if n := settledPass(t, st, at, settledRows, settledChars); n != 0 {
		t.Fatalf("pass at %.0f compacted %d rows, want 0", at, n)
	}
	if n := st.writes.Load() - before; n != 0 {
		t.Fatalf("pass at %.0f made %d writes, want 0", at, n)
	}
	if n := reads.stats().Reads - read; n != 1 {
		t.Fatalf("pass at %.0f made %d reads, want 1", at, n)
	}
}

// Settled results stay byte-identical inside RetryHorizon and compact past it while preserving reply, flags, and usage.
func TestSettledResultsReplayInsideTheHorizonAndKeepTheReplyAfter(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	id := settledInput(t, st, l, epoch, session, "r1", settledT0)
	raw := settledStored(t, st, id)
	before, err := l.SettledResult(ctx, id, nil)
	if err != nil || before == nil {
		t.Fatalf("SettledResult() = %+v, %v", before, err)
	}
	inner, _ := before.Result.Value("result").(*jsonx.Object)
	for _, key := range []string{"messages", "last_reasoning", "_turn_user_row"} {
		if _, held := inner.Get(key); !held {
			t.Fatalf("settled result missing key %s: %s", key, raw)
		}
	}
	if n := settledPass(t, st, settledT0+horizon-60, settledRows, settledChars); n != 0 || settledStored(t, st, id) != raw {
		t.Fatalf("pass inside horizon compacted %d rows (%s), want 0 (%s)", n, settledStored(t, st, id), raw)
	}
	inside, err := l.SettledResult(ctx, id, nil)
	if err != nil || inside == nil || !jsonx.Equal(inside.Result, before.Result) {
		t.Fatalf("in-horizon SettledResult = %+v, %v", inside, err)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 {
		t.Fatalf("pass past horizon compacted %d rows, want 1", n)
	}
	kept := inner.Clone()
	for _, key := range []string{"messages", "last_reasoning", "tools", "_turn_user_row"} {
		kept.Delete(key)
	}
	kept.Set("messages", []any{})
	want := before.Result.Clone()
	want.Set("result", kept)
	after, err := l.SettledResult(ctx, id, nil)
	if err != nil || after == nil || !jsonx.Equal(after.Result, want) {
		t.Fatalf("compacted SettledResult = %+v, %v, want %s", after, err, jsonx.Text(want))
	}
	compacted, _ := after.Result.Value("result").(*jsonx.Object)
	if compacted.Value("final_response") != "reply to r1" || compacted.Value("completed") != true || !settledCompact(t, st, id) ||
		!settledVisited(t, st, id) {
		t.Fatalf("compacted result = %s", jsonx.Text(after.Result))
	}
	if got := fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, session); got != "1" {
		t.Fatalf("live session count = %s, want 1", got)
	}
	replay, created, err := l.Admit(ctx, admInput(epoch, session, "r1", "ask r1"))
	if err != nil || created || replay.ID != id || replay.Status != authority.AdmissionTerminal || replay.Outcome != authority.OutcomeCompleted {
		t.Fatalf("exact retry = %+v, %v, %v", replay, created, err)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// Queued, started, unknown, and steering admissions are skipped by compaction regardless of old settled_at timestamps.
func TestSettledResultsWaitForTheSettlementOfTheirInput(t *testing.T) {
	t.Parallel()
	horizon := authority.RetryHorizon.Seconds()
	for _, c := range []struct{ status, outcome string }{{"started", ""}, {"queued", ""}, {"unknown", ""}, {"terminal", authority.Steering}} {
		t.Run(strings.TrimSpace(c.status+" "+c.outcome), func(t *testing.T) {
			st, l, epoch, session := admOpen(t)
			held := settledInput(t, st, l, epoch, session, "r1", settledT0)
			done := settledInput(t, st, l, epoch, authoritySession(t, st), "r2", settledT0)
			fencedExec(t, st, `UPDATE admissions SET status = ?, outcome = NULLIF(?, '') WHERE admission_id = ?`, c.status, c.outcome, held)
			raw := settledStored(t, st, held)
			for _, at := range []float64{settledT0, settledT0 + 2*settledDay} {
				if n := settledPass(t, st, at, settledRows, settledChars); n != 0 {
					t.Fatalf("pass at %.0f compacted %d rows inside horizon", at, n)
				}
			}
			if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 || !settledCompact(t, st, done) ||
				settledStored(t, st, held) != raw || settledVisited(t, st, held) {
				t.Fatalf("pass past horizon = %d, unsettled=%s", n, settledStored(t, st, held))
			}
			again := settledT0 + horizon + 2*settledDay
			fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed', settled_at = ? WHERE admission_id = ?`, again, held)
			if n := settledPass(t, st, again+horizon-settledDay, settledRows, settledChars); n != 0 || settledStored(t, st, held) != raw {
				t.Fatalf("pass before second-settle horizon compacted %d rows", n)
			}
			if n := settledPass(t, st, again+horizon, settledRows, settledChars); n != 1 || !settledCompact(t, st, held) {
				t.Fatalf("pass at second-settle horizon compacted %d rows, want 1", n)
			}
			settledDrained(t, st, again+horizon+60)
		})
	}
}

// Long-lived unknown admissions do not block compaction of settled admissions.
func TestSettledCompactionPassesLongLivedUnknownInputs(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	paused := authoritySession(t, st)
	err := st.write(ctx, func(tx *sql.Tx) error {
		for n := range 257 {
			id := "paused-" + strconv.Itoa(n)
			if _, err := tx.ExecContext(ctx, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json,
				payload_digest, intent, status, owner_epoch, generation, created_at, started_at, attempts) VALUES (?, ?, 'local:p', ?, '[]',
				'{"text":"paused"}', 'd', 'queue', 'unknown', ?, 1, ?, ?, 1)`, id, id, paused, int64(epoch), settledT0, settledT0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for n := range 5 {
		ids = append(ids, settledInput(t, st, l, epoch, session, "r"+strconv.Itoa(n), settledT0))
	}
	if n := settledPass(t, st, settledT0, settledRows, settledChars); n != 0 {
		t.Fatalf("pass inside horizon compacted %d rows", n)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 5 {
		t.Fatalf("pass beside 257 unknown rows compacted %d rows, want 5", n)
	}
	for _, id := range ids {
		if !settledCompact(t, st, id) {
			t.Fatalf("admission %s uncompacted: %s", id, settledStored(t, st, id))
		}
	}
	if got := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE status = 'unknown' AND compacted = 0`); got != 257 {
		t.Fatalf("unvisited unknown count = %d, want 257", got)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// Each pass respects its row and character budgets in settlement order and marks null-result admissions visited without counting them.
func TestSettledCompactionIsBoundedPerPass(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	sessions := []string{session, authoritySession(t, st)}
	var ids []string
	for n := range 5 {
		ids = append(ids, settledInput(t, st, l, epoch, sessions[n%2], "r"+strconv.Itoa(n), settledT0+float64(n)))
	}
	if n := settledPass(t, st, settledT0, settledRows, settledChars); n != 0 {
		t.Fatalf("pass at first settlement compacted %d rows", n)
	}
	late := settledInput(t, st, l, epoch, sessions[0], "late", settledT0+3600)
	at := settledT0 + horizon + 10
	for _, pass := range []struct {
		rows             int
		chars            int64
		compacted, total int
	}{{2, settledChars, 2, 2}, {settledRows, 1, 1, 3}, {settledRows, settledChars, 2, 5}} {
		if n := settledPass(t, st, at, pass.rows, pass.chars); n != pass.compacted {
			t.Fatalf("pass(%d, %d) compacted %d rows, want %d", pass.rows, pass.chars, n, pass.compacted)
		}
		for i, id := range ids {
			if settledCompact(t, st, id) != (i < pass.total) {
				t.Fatalf("after pass(%d, %d), row %d = %s", pass.rows, pass.chars, i, settledStored(t, st, id))
			}
		}
	}
	if settledCompact(t, st, late) || settledVisited(t, st, late) {
		t.Fatal("later admission was visited prematurely")
	}
	settledDrained(t, st, settledT0+horizon+3599)
	if n := settledPass(t, st, settledT0+horizon+3600, settledRows, settledChars); n != 1 || !settledCompact(t, st, late) {
		t.Fatalf("pass at late horizon compacted %d rows, want 1", n)
	}
	settledDrained(t, st, settledT0+horizon+3660)
	var cancelled []string
	for n := range 5 {
		a := admAdmit(t, l, admInput(epoch, sessions[1], "c"+strconv.Itoa(n), "cancel me"), true)
		if _, err := l.Cancel(ctx, epoch, a.ID); err != nil {
			t.Fatal(err)
		}
		fencedExec(t, st, `UPDATE admissions SET settled_at = ? WHERE admission_id = ?`, settledT0+3*horizon, a.ID)
		cancelled = append(cancelled, a.ID)
	}
	settledDrained(t, st, settledT0+3*horizon+3600)
	if n := settledPass(t, st, settledT0+4*horizon, 2, settledChars); n != 0 {
		t.Fatalf("pass over null-result rows compacted %d rows", n)
	}
	for i, id := range cancelled {
		if settledVisited(t, st, id) != (i < 2) || settledStored(t, st, id) != "" {
			t.Fatalf("cancelled row %d after 2-row pass: visited=%v result=%q", i, settledVisited(t, st, id), settledStored(t, st, id))
		}
	}
	if n := settledPass(t, st, settledT0+4*horizon, settledRows, settledChars); n != 0 {
		t.Fatalf("second pass over null-result rows compacted %d rows", n)
	}
	for i, id := range cancelled {
		if !settledVisited(t, st, id) {
			t.Fatalf("cancelled row %d left unvisited", i)
		}
	}
	settledDrained(t, st, settledT0+4*horizon+60)
}

// Character budgets accumulate pre-compaction result lengths and halt once met.
func TestSettledCompactionSpendsTheStoredLength(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	horizon := authority.RetryHorizon.Seconds()
	var ids []string
	for n := range 4 {
		ids = append(ids, settledInput(t, st, l, epoch, session, "r"+strconv.Itoa(n), settledT0+float64(n)))
	}
	length := func(id string) int64 {
		t.Helper()
		return admNumber(t, st, `SELECT length(result_json) FROM admissions WHERE admission_id = ?`, id)
	}
	first, second := length(ids[0]), length(ids[1])
	if n := settledPass(t, st, settledT0+horizon+10, settledRows, first); n != 1 || !settledCompact(t, st, ids[0]) || settledVisited(t, st, ids[1]) {
		t.Fatalf("pass(chars=%d) compacted %d rows, want 1", first, n)
	}
	if n := settledPass(t, st, settledT0+horizon+10, settledRows, second+1); n != 2 || !settledCompact(t, st, ids[1]) ||
		!settledCompact(t, st, ids[2]) || settledVisited(t, st, ids[3]) {
		t.Fatalf("pass(chars=%d) compacted %d rows, want 2", second+1, n)
	}
	if n := settledPass(t, st, settledT0+horizon+10, settledRows, settledChars); n != 1 || !settledCompact(t, st, ids[3]) {
		t.Fatalf("final pass compacted %d rows, want 1", n)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// Every terminal admission path stamps settled_at so compaction reaches it after RetryHorizon, while steered rows wait until their parent turn settles.
func TestSettledCompactionReachesEverySettlement(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	done := admAdmit(t, l, admInput(epoch, session, "done", "ask done"), true)
	steered := admAdmit(t, l, admInput(epoch, session, "steered", "and this"), true)
	claimed := admClaim(t, l, epoch, session, done.ID)
	if _, passed, err := l.Steer(ctx, claimed.Fence(), steered.ID); err != nil || !passed {
		t.Fatalf("Steer() = %v, %v", passed, err)
	}
	result := map[string]any{"result": map[string]any{"final_response": "reply to done", "completed": true, "last_reasoning": "why",
		"messages": []any{map[string]any{"role": "user", "content": "ask done"}, map[string]any{"role": "assistant", "content": "reply to done"}}}}
	if _, err := l.Settle(ctx, claimed.Fence(), done.ID, authority.OutcomeCompleted, result, map[string]bool{steered.ID: true}, nil); err != nil {
		t.Fatal(err)
	}
	cancelled := admAdmit(t, l, admInput(epoch, session, "cancelled", "never mind"), true)
	if _, err := l.Cancel(ctx, epoch, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	superseded := admAdmit(t, l, admInput(epoch, session, "superseded", "first draft"), true)
	in := admInput(epoch, session, "cut", "second draft")
	in.Supersedes = superseded.ID
	cut := admAdmit(t, l, in, true)
	cutClaim := admClaim(t, l, epoch, session, cut.ID)
	if status, err := l.MarkUnknown(ctx, cutClaim.Fence(), cut.ID, nil); err != nil || status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	if _, err := l.ResolveUnknown(ctx, epoch, cut.ID, cutClaim.Generation, "", nil); err != nil {
		t.Fatal(err)
	}
	running := admAdmit(t, l, admInput(epoch, session, "running", "proceed"), true)
	steeredLive := admAdmit(t, l, admInput(epoch, session, "steered-live", "injected"), true)
	if _, passed, err := l.Steer(ctx, admClaim(t, l, epoch, session, running.ID).Fence(), steeredLive.ID); err != nil || !passed {
		t.Fatalf("Steer() = %v, %v", passed, err)
	}
	settled := map[string]string{done.ID: "terminal:completed", steered.ID: "terminal:steered", cancelled.ID: "terminal:cancelled",
		superseded.ID: "terminal:cancelled", cut.ID: "terminal:interrupted"}
	for id, want := range settled {
		if got := admStatus(t, st, id); got != want {
			t.Fatalf("admission %s status = %s, want %s", id, got, want)
		}
	}
	end := now()
	settledDrained(t, st, end)
	if n := settledPass(t, st, end+horizon, settledRows, settledChars); n != 1 || !settledCompact(t, st, done.ID) {
		t.Fatalf("pass past settlement horizon compacted %d rows, want 1", n)
	}
	for id := range settled {
		if !settledVisited(t, st, id) {
			t.Fatalf("admission %s (%s) left unvisited", id, admStatus(t, st, id))
		}
	}
	for _, id := range []string{running.ID, steeredLive.ID} {
		if settledVisited(t, st, id) {
			t.Fatalf("admission %s (%s) unexpectedly visited", id, admStatus(t, st, id))
		}
	}
	settledDrained(t, st, end+horizon+60)
	begunEpoch(t, st, "again")
	if got, turn := admStatus(t, st, steeredLive.ID), admStatus(t, st, running.ID); got != "terminal:interrupted" || turn != "unknown:" {
		t.Fatalf("after epoch takeover: steered=%s turn=%s", got, turn)
	}
	taken := now()
	settledDrained(t, st, taken)
	if n := settledPass(t, st, taken+horizon, settledRows, settledChars); n != 0 || !settledVisited(t, st, steeredLive.ID) ||
		settledVisited(t, st, running.ID) {
		t.Fatalf("post-takeover pass = %d, steered_visited=%v, turn_visited=%v", n, settledVisited(t, st, steeredLive.ID), settledVisited(t, st, running.ID))
	}
	settledDrained(t, st, taken+horizon+60)
}

// Deleting a session compacts its admissions into retired_admissions, while live compaction skips retired rows.
func TestSettledCompactionLeavesADeletedSessionToRetirement(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	gone := settledInput(t, st, l, epoch, session, "r1", settledT0)
	kept := settledInput(t, st, l, epoch, authoritySession(t, st), "r2", settledT0)
	if n := settledPass(t, st, settledT0, settledRows, settledChars); n != 0 {
		t.Fatalf("pass at settlement compacted %d rows", n)
	}
	want, err := compactStored(settledStored(t, st, gone))
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := st.Delete(ctx, session); err != nil || !slices.Equal(removed, []string{session}) {
		t.Fatalf("Delete() = %v, %v", removed, err)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE admission_id = ?`, gone); n != 0 {
		t.Fatalf("Delete left %d rows in admissions", n)
	}
	retired := fencedText(t, st, `SELECT result_json FROM retired_admissions WHERE admission_id = ?`, gone)
	if retired != want {
		t.Fatalf("retired result_json = %s, want %s", retired, want)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 || !settledCompact(t, st, kept) {
		t.Fatalf("pass past horizon compacted %d rows, want live session row", n)
	}
	if got := fencedText(t, st, `SELECT result_json FROM retired_admissions WHERE admission_id = ?`, gone); got != retired {
		t.Fatalf("retired result_json changed to %s, want %s", got, retired)
	}
	found, err := l.SettledResult(ctx, gone, nil)
	if err != nil || found == nil || found.Admission.Retired.IsZero() {
		t.Fatalf("SettledResult(retired) = %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "reply to r1" {
		t.Fatalf("retired result lost final_response: %s", jsonx.Text(found.Result))
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// CompactSettled performs zero writes when no row is due and one write when due rows exist.
func TestCompactSettledWritesOnlyWhenAnInputIsDue(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	reads := budgetOf(st.path)
	quiet := func(what string) {
		t.Helper()
		before, read := st.writes.Load(), reads.stats().Reads
		if n, err := st.CompactSettled(ctx); err != nil || n != 0 {
			t.Fatalf("CompactSettled() on %s = %d, %v, want 0", what, n, err)
		}
		if n := st.writes.Load() - before; n != 0 {
			t.Fatalf("CompactSettled() on %s made %d writes, want 0", what, n)
		}
		if n := reads.stats().Reads - read; n != 1 {
			t.Fatalf("CompactSettled() on %s made %d reads, want 1", what, n)
		}
	}
	quiet("empty ledger")
	fresh := settledInput(t, st, l, epoch, session, "fresh", now())
	quiet("in-horizon result")
	aged := settledInput(t, st, l, epoch, session, "aged", now()-authority.RetryHorizon.Seconds()-3600)
	before, read := st.writes.Load(), reads.stats().Reads
	if n, err := st.CompactSettled(ctx); err != nil || n != 1 {
		t.Fatalf("CompactSettled() past horizon = %d, %v, want 1", n, err)
	}
	if writes, made := st.writes.Load()-before, reads.stats().Reads-read; writes != 1 || made != 1 {
		t.Fatalf("CompactSettled() past horizon made %d writes and %d reads, want 1 each", writes, made)
	}
	if !settledCompact(t, st, aged) || settledCompact(t, st, fresh) || settledVisited(t, st, fresh) {
		t.Fatalf("aged=%s fresh=%s", settledStored(t, st, aged), settledStored(t, st, fresh))
	}
	quiet("drained ledger")
}

// compactStored strips transcript keys, preserves _stored escapes and non-object inner results, is idempotent, and rejects non-object JSON.
func TestCompactStoredKeepsTheReplyAndDropsTheTranscript(t *testing.T) {
	t.Parallel()
	stored, err := ledgerResult(map[string]any{"result": map[string]any{"final_response": "done", "completed": true, "last_reasoning": "why",
		"messages": []any{
			map[string]any{"role": "user", "content": "go", "api_content": "go with context"},
			map[string]any{"role": "assistant", "content": "done"},
		}}, "usage": map[string]any{"input_tokens": 3}}, `{"text":"go"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, `"_stored":{"reply_ref":0,"v":1}`) || !strings.Contains(stored, `"_turn_user_row"`) {
		t.Fatalf("stored result missing reply_ref or _turn_user_row: %s", stored)
	}
	escaped, err := ledgerResult(map[string]any{"_stored": "mine", "result": map[string]any{"final_response": "x", "messages": []any{
		map[string]any{"role": "user", "content": "go"}, map[string]any{"role": "assistant", "content": "x"}}}}, `{"text":"go"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ stored, want string }{
		{stored, `{"result":{"_messages_are_turn_suffix":true,"completed":true,"final_response":"done","messages":[]},"usage":{"input_tokens":3}}`},
		{escaped, `{"_stored":{"raw":"mine","v":1},"result":{"_messages_are_turn_suffix":true,"final_response":"x","messages":[]}}`},
		{`{"result":{"final_response":"r","messages":[{"content":"r","role":"assistant"}],"tools":["t"],"turn_exit_reason":"text_response"}}`,
			`{"result":{"final_response":"r","messages":[],"turn_exit_reason":"text_response"}}`},
		{`{"result":{"_turn_user_row":{"content":"go","role":"user"},"final_response":"r"}}`, `{"result":{"final_response":"r","messages":[]}}`},
		{`{"answer":42}`, `{"answer":42}`},
		{`{"result":"text","x":1}`, `{"result":"text","x":1}`},
	} {
		got, err := compactStored(c.stored)
		if err != nil || got != c.want {
			t.Fatalf("compactStored(%s) = %s, %v, want %s", c.stored, got, err, c.want)
		}
		again, err := compactStored(got)
		if err != nil || again != got {
			t.Fatalf("compactStored(%s) = %s, %v, want it unchanged", got, again, err)
		}
	}
	loaded, err := loadResult(`{"_stored":{"raw":"mine","v":1},"result":{"_messages_are_turn_suffix":true,"final_response":"x","messages":[]}}`)
	if err != nil || loaded.Value("_stored") != "mine" {
		t.Fatalf("escaped _stored decoded as %v, %v", loaded, err)
	}
	for _, text := range []string{`[1,2]`, `"text"`, `not json`, ``} {
		_, err := compactStored(text)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "compactStored("+strconv.Quote(text)+")")
	}
}
