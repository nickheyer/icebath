package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// settledT0 is the time, in seconds, that the tests stamp as the settlement of their first inputs, and settledDay is a day in seconds
const (
	settledT0  = 1_800_000_000.0
	settledDay = 86400.0
)

// settledInput admits the input with the request id to the session, claims it, settles it completed with a turn result that carries
// copies of the transcript (the messages, the last reasoning and the user row the model saw), stamps its settlement at the time given, in
// seconds, and returns its admission id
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

// settledStored returns the stored result text of the input, empty for NULL
func settledStored(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT result_json FROM admissions WHERE admission_id = ?`, id)
}

// settledCompact reports whether the stored result of the input lost its copies of the transcript: its messages are an empty list, and
// it holds no last reasoning, tool list or user row
func settledCompact(t *testing.T, st *store, id string) bool {
	t.Helper()
	result, err := loadResult(settledStored(t, st, id))
	if err != nil {
		t.Fatalf("the stored result of %s does not load: %v", id, err)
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

// settledVisited reports whether a compaction pass visited the input
func settledVisited(t *testing.T, st *store, id string) bool {
	t.Helper()
	return fencedText(t, st, `SELECT compacted FROM admissions WHERE admission_id = ?`, id) == "1"
}

// settledPass runs one compaction pass as of the time given, in seconds, with the bounds given, and returns how many results it
// compacted
func settledPass(t *testing.T, st *store, at float64, rows int, chars int64) int {
	t.Helper()
	n, err := st.compactPass(t.Context(), at-authority.RetryHorizon.Seconds(), rows, chars)
	if err != nil {
		t.Fatalf("a compaction pass at %.0f: %v", at, err)
	}
	return n
}

// settledDrained fails the test unless a pass at the time given finds nothing due: it compacts nothing, reads once and writes nothing
func settledDrained(t *testing.T, st *store, at float64) {
	t.Helper()
	reads := budgetOf(st.path)
	before, read := st.writes.Load(), reads.stats().Reads
	if n := settledPass(t, st, at, settledRows, settledChars); n != 0 {
		t.Fatalf("a pass at %.0f with nothing due compacted %d results", at, n)
	}
	if n := st.writes.Load() - before; n != 0 {
		t.Fatalf("a pass at %.0f with nothing due made %d writes, want none", at, n)
	}
	if n := reads.stats().Reads - read; n != 1 {
		t.Fatalf("a pass at %.0f with nothing due made %d reads, want one", at, n)
	}
}

// An exact retry inside the retry horizon reads the stored result byte for byte. Past the horizon a pass compacts it: the reply, the
// flags and the usage stay and the copies of the transcript go, the live session stays, and the same input sent again still answers from
// its settled row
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
			t.Fatalf("the settled result holds no %s to compact: %s", key, raw)
		}
	}
	if n := settledPass(t, st, settledT0+horizon-60, settledRows, settledChars); n != 0 || settledStored(t, st, id) != raw {
		t.Fatalf("a pass inside the horizon compacted %d results and left %s, want %s", n, settledStored(t, st, id), raw)
	}
	inside, err := l.SettledResult(ctx, id, nil)
	if err != nil || inside == nil || !jsonx.Equal(inside.Result, before.Result) {
		t.Fatalf("the result read inside the horizon answered %+v, %v", inside, err)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 {
		t.Fatalf("a pass past the horizon compacted %d results, want 1", n)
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
		t.Fatalf("the compacted result reads %+v, %v, want %s", after, err, jsonx.Text(want))
	}
	compacted, _ := after.Result.Value("result").(*jsonx.Object)
	if compacted.Value("final_response") != "reply to r1" || compacted.Value("completed") != true || !settledCompact(t, st, id) ||
		!settledVisited(t, st, id) {
		t.Fatalf("the compacted result reads %s", jsonx.Text(after.Result))
	}
	if got := fencedText(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, session); got != "1" {
		t.Fatalf("the live session of the compacted input reads %s rows", got)
	}
	replay, created, err := l.Admit(ctx, admInput(epoch, session, "r1", "ask r1"))
	if err != nil || created || replay.ID != id || replay.Status != authority.AdmissionTerminal || replay.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the same input sent again answered %+v, %v, %v", replay, created, err)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// An input that is queued, started, unknown or passed to a running turn is never compacted, also while it holds a result and an old
// settlement time from an earlier settlement, and once it settles again its result ages from that settlement, the horizon itself
// included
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
					t.Fatalf("a pass at %.0f compacted %d results inside the horizon", at, n)
				}
			}
			if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 || !settledCompact(t, st, done) ||
				settledStored(t, st, held) != raw || settledVisited(t, st, held) {
				t.Fatalf("a pass past the horizon compacted %d results, and the unsettled input reads %s", n, settledStored(t, st, held))
			}
			again := settledT0 + horizon + 2*settledDay
			fencedExec(t, st, `UPDATE admissions SET status = 'terminal', outcome = 'completed', settled_at = ? WHERE admission_id = ?`, again, held)
			if n := settledPass(t, st, again+horizon-settledDay, settledRows, settledChars); n != 0 || settledStored(t, st, held) != raw {
				t.Fatalf("a pass a day before the horizon of the later settlement compacted %d results", n)
			}
			if n := settledPass(t, st, again+horizon, settledRows, settledChars); n != 1 || !settledCompact(t, st, held) {
				t.Fatalf("a pass at the horizon of the later settlement compacted %d results, want 1", n)
			}
			settledDrained(t, st, again+horizon+60)
		})
	}
}

// Inputs whose turns stay unknown for a long time never hold up the compaction of the inputs that settled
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
		t.Fatalf("a pass inside the horizon compacted %d results", n)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 5 {
		t.Fatalf("a pass past the horizon beside 257 unknown inputs compacted %d results, want 5", n)
	}
	for _, id := range ids {
		if !settledCompact(t, st, id) {
			t.Fatalf("the settled input %s reads %s", id, settledStored(t, st, id))
		}
	}
	if got := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE status = 'unknown' AND compacted = 0`); got != 257 {
		t.Fatalf("%d unknown inputs are left unvisited, want 257", got)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// A pass visits at most its row bound and stops once its character bound is spent after one compaction, oldest settlement first. An
// input that settles later ages from its own settlement, the horizon itself included. Inputs that settled without a stored result spend
// the row bound of a pass all the same, keep no result and are not visited again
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
		t.Fatalf("a pass at the first settlement compacted %d results", n)
	}
	late := settledInput(t, st, l, epoch, sessions[0], "late", settledT0+3600)
	at := settledT0 + horizon + 10
	for _, pass := range []struct {
		rows             int
		chars            int64
		compacted, total int
	}{{2, settledChars, 2, 2}, {settledRows, 1, 1, 3}, {settledRows, settledChars, 2, 5}} {
		if n := settledPass(t, st, at, pass.rows, pass.chars); n != pass.compacted {
			t.Fatalf("a pass bounded to %d rows and %d characters compacted %d results, want %d", pass.rows, pass.chars, n, pass.compacted)
		}
		for i, id := range ids {
			if settledCompact(t, st, id) != (i < pass.total) {
				t.Fatalf("after a pass bounded to %d rows and %d characters, input %d of the settlement order reads %s", pass.rows, pass.chars, i,
					settledStored(t, st, id))
			}
		}
	}
	if settledCompact(t, st, late) || settledVisited(t, st, late) {
		t.Fatal("an input that settled an hour after the others was visited with them")
	}
	settledDrained(t, st, settledT0+horizon+3599)
	if n := settledPass(t, st, settledT0+horizon+3600, settledRows, settledChars); n != 1 || !settledCompact(t, st, late) {
		t.Fatalf("a pass at the horizon of the later settlement compacted %d results, want 1", n)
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
		t.Fatalf("a pass over inputs without results compacted %d results", n)
	}
	for i, id := range cancelled {
		if settledVisited(t, st, id) != (i < 2) || settledStored(t, st, id) != "" {
			t.Fatalf("after a pass bounded to 2 rows, cancelled input %d reads visited %v with the result %q", i, settledVisited(t, st, id),
				settledStored(t, st, id))
		}
	}
	if n := settledPass(t, st, settledT0+4*horizon, settledRows, settledChars); n != 0 {
		t.Fatalf("the pass over the rest of the inputs without results compacted %d results", n)
	}
	for i, id := range cancelled {
		if !settledVisited(t, st, id) {
			t.Fatalf("cancelled input %d was left unvisited", i)
		}
	}
	settledDrained(t, st, settledT0+4*horizon+60)
}

// The character bound of a pass counts each result at its stored length before its compaction, and a pass stops once the spent length
// reaches the bound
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
		t.Fatalf("a pass bounded to the length of the first result compacted %d results, want 1", n)
	}
	if n := settledPass(t, st, settledT0+horizon+10, settledRows, second+1); n != 2 || !settledCompact(t, st, ids[1]) ||
		!settledCompact(t, st, ids[2]) || settledVisited(t, st, ids[3]) {
		t.Fatalf("a pass bounded one character past the length of the next result compacted %d results, want 2", n)
	}
	if n := settledPass(t, st, settledT0+horizon+10, settledRows, settledChars); n != 1 || !settledCompact(t, st, ids[3]) {
		t.Fatalf("the pass after the bounded ones compacted %d results, want 1", n)
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// Every verb that settles an input stamps the settlement the input ages from, and an input passed to a running turn ages from nothing
// until that turn is decided: a completed turn with its result, the input passed to it that it steered, a cancelled input, a superseded
// one, a turn cut short and resolved, and a passed input whose turn ended with the epoch that ran it. A pass as of the settlements finds
// nothing due, and a pass past their horizon visits each settled input once, compacts the one result they kept and leaves the running turn
// and the input passed to it as they are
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
	running := admAdmit(t, l, admInput(epoch, session, "running", "go on"), true)
	held := admAdmit(t, l, admInput(epoch, session, "held", "passed on"), true)
	if _, passed, err := l.Steer(ctx, admClaim(t, l, epoch, session, running.ID).Fence(), held.ID); err != nil || !passed {
		t.Fatalf("Steer() = %v, %v", passed, err)
	}
	settled := map[string]string{done.ID: "terminal:completed", steered.ID: "terminal:steered", cancelled.ID: "terminal:cancelled",
		superseded.ID: "terminal:cancelled", cut.ID: "terminal:interrupted"}
	for id, want := range settled {
		if got := admStatus(t, st, id); got != want {
			t.Fatalf("the settled input %s reads %s, want %s", id, got, want)
		}
	}
	end := now()
	settledDrained(t, st, end)
	if n := settledPass(t, st, end+horizon, settledRows, settledChars); n != 1 || !settledCompact(t, st, done.ID) {
		t.Fatalf("a pass past the horizon of every settlement compacted %d results, want the one result they kept", n)
	}
	for id := range settled {
		if !settledVisited(t, st, id) {
			t.Fatalf("the settled input %s reads %s and was left unvisited", id, admStatus(t, st, id))
		}
	}
	for _, id := range []string{running.ID, held.ID} {
		if settledVisited(t, st, id) {
			t.Fatalf("the input %s reads %s and was visited", id, admStatus(t, st, id))
		}
	}
	settledDrained(t, st, end+horizon+60)
	begunEpoch(t, st, "again")
	if got, turn := admStatus(t, st, held.ID), admStatus(t, st, running.ID); got != "terminal:interrupted" || turn != "unknown:" {
		t.Fatalf("after the epoch that ran the turn ended, the passed input reads %s and the turn %s", got, turn)
	}
	taken := now()
	settledDrained(t, st, taken)
	if n := settledPass(t, st, taken+horizon, settledRows, settledChars); n != 0 || !settledVisited(t, st, held.ID) ||
		settledVisited(t, st, running.ID) {
		t.Fatalf("a pass past the horizon of the passed input compacted %d results, visited it %v and visited the unknown turn %v", n,
			settledVisited(t, st, held.ID), settledVisited(t, st, running.ID))
	}
	settledDrained(t, st, taken+horizon+60)
}

// The delete of a session inside the horizon moves its inputs out of the ledger to their retired copies, which keep the result their
// retirement compacted, and a pass compacts only the inputs of live sessions and leaves each retired copy as the delete wrote it
func TestSettledCompactionLeavesADeletedSessionToRetirement(t *testing.T) {
	t.Parallel()
	st, l, epoch, session := admOpen(t)
	ctx := t.Context()
	horizon := authority.RetryHorizon.Seconds()
	gone := settledInput(t, st, l, epoch, session, "r1", settledT0)
	kept := settledInput(t, st, l, epoch, authoritySession(t, st), "r2", settledT0)
	if n := settledPass(t, st, settledT0, settledRows, settledChars); n != 0 {
		t.Fatalf("a pass at the settlement compacted %d results", n)
	}
	want, err := compactStored(settledStored(t, st, gone))
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := st.Delete(ctx, session); err != nil || !slices.Equal(removed, []string{session}) {
		t.Fatalf("Delete() = %v, %v", removed, err)
	}
	if n := admNumber(t, st, `SELECT COUNT(*) FROM admissions WHERE admission_id = ?`, gone); n != 0 {
		t.Fatalf("the delete left the input of the deleted session in the ledger %d times", n)
	}
	retired := fencedText(t, st, `SELECT result_json FROM retired_admissions WHERE admission_id = ?`, gone)
	if retired != want {
		t.Fatalf("the retired copy holds %s, want the compacted result %s", retired, want)
	}
	if n := settledPass(t, st, settledT0+horizon+1, settledRows, settledChars); n != 1 || !settledCompact(t, st, kept) {
		t.Fatalf("a pass past the horizon compacted %d results, want the input of the live session", n)
	}
	if got := fencedText(t, st, `SELECT result_json FROM retired_admissions WHERE admission_id = ?`, gone); got != retired {
		t.Fatalf("the retired copy holds %s after the pass, want %s", got, retired)
	}
	found, err := l.SettledResult(ctx, gone, nil)
	if err != nil || found == nil || found.Admission.Retired.IsZero() {
		t.Fatalf("the result read of the retired input answered %+v, %v", found, err)
	}
	if inner, _ := found.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "reply to r1" {
		t.Fatalf("the retired result lost its reply: %s", jsonx.Text(found.Result))
	}
	settledDrained(t, st, settledT0+horizon+60)
}

// CompactSettled reads once and writes nothing while no settled input is past the retry horizon, and compacts an input once it is, in one
// read and one write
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
			t.Fatalf("CompactSettled() on %s made %d writes, want none", what, n)
		}
		if n := reads.stats().Reads - read; n != 1 {
			t.Fatalf("CompactSettled() on %s made %d reads, want one", what, n)
		}
	}
	quiet("an empty ledger")
	fresh := settledInput(t, st, l, epoch, session, "fresh", now())
	quiet("a result settled inside the horizon")
	aged := settledInput(t, st, l, epoch, session, "aged", now()-authority.RetryHorizon.Seconds()-3600)
	before, read := st.writes.Load(), reads.stats().Reads
	if n, err := st.CompactSettled(ctx); err != nil || n != 1 {
		t.Fatalf("CompactSettled() past the horizon = %d, %v, want 1", n, err)
	}
	if writes, made := st.writes.Load()-before, reads.stats().Reads-read; writes != 1 || made != 1 {
		t.Fatalf("CompactSettled() past the horizon made %d writes and %d reads, want one of each", writes, made)
	}
	if !settledCompact(t, st, aged) || settledCompact(t, st, fresh) || settledVisited(t, st, fresh) {
		t.Fatalf("the aged input reads %s and the fresh one %s", settledStored(t, st, aged), settledStored(t, st, fresh))
	}
	quiet("a ledger whose aged results are compacted")
}

// compactStored keeps the reply, the flags and the usage of a stored result and drops its copies of the transcript. It keeps an escaped
// _stored value escaped, leaves a result without an inner result object as it is, writes the same text for a compacted result, and
// refuses a stored text that is not a JSON object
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
		t.Fatalf("the stored result keeps no reply reference or user row: %s", stored)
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
		t.Fatalf("the escaped value of the compacted result reads back as %v, %v", loaded, err)
	}
	for _, text := range []string{`[1,2]`, `"text"`, `not json`, ``} {
		_, err := compactStored(text)
		refusedWith(t, err, fault.ReasonStorageUnavailable, "the compaction of "+strconv.Quote(text))
	}
}
