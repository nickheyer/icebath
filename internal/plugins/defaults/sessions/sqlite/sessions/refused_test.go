package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rtNotice is the notice the tests store with a refused message
const rtNotice = "refused: try a different query"

// rtSession stores the messages in a new session the test's process runs and returns the session
func rtSession(t *testing.T, st *store, list ...*sessionsv1.Message) string {
	t.Helper()
	id := ownedTestSession(t, st)
	if len(list) > 0 {
		if err := st.Append(t.Context(), id, list...); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// rtPrior is an answered exchange
func rtPrior() []*sessionsv1.Message {
	return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "hello"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "hi there")}
}

// rtRun is a refused turn that ran a tool before the refusal: the ask, the call and its result
func rtRun() []*sessionsv1.Message {
	return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"), callMessage("t1", "{}"), resultMessage("t1", "ran")}
}

// rtLines writes each message as its role, text and display kind
func rtLines(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = roles[m.GetRole()] + ":" + m.GetText() + ":" + m.GetDisplay()
	}
	return out
}

// rtModel reads what the model is sent of the session
func rtModel(t *testing.T, st *store, id string) []string {
	t.Helper()
	list, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	return rtLines(list)
}

// rtPriorLines is what rtPrior reads as
var rtPriorLines = []string{"user:hello:", "assistant:hi there:"}

// The refused turn, the ask with its tool round, leaves what the model reads in one write, and the ask stays on screen as folded history of
// the refused kind with the notice in its display metadata, beside the keys another writer set. The rewind is counted, the counts are taken
// again, a notice told during the turn stays after the ask, and a store opened anew on the file reads both halves (upstream
// test_the_refused_turn_leaves_the_model_and_stays_on_screen_tagged, test_refused_turn_leaves_the_model_but_stays_in_the_display,
// test_refused_turn_survives_a_simulated_reopen, test_retention_applies_both_halves_in_one_write)
func TestRetainRefusedTakesTheTurnOutOfTheModelAndKeepsItShown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	run := rtRun()
	id := rtSession(t, st, append(rtPrior(), run...)...)
	rowsExec(t, st, `UPDATE messages SET display_metadata = '{"kept":1}' WHERE id = ?`, run[0].GetId())
	if err := st.Note(ctx, id, run[2].GetId(), "Trying a fallback model."); err != nil {
		t.Fatal(err)
	}
	before := turnRewinds(t, st, id)
	if retained, err := st.RetainRefused(ctx, id, 0, rtNotice); err != nil || !retained {
		t.Fatalf("the refused turn was not retained: %v %v", retained, err)
	}
	shownLines := append(slices.Clone(rtPriorLines), "user:the blocked ask:"+sessions.RefusedKind)
	for _, reader := range []*store{st, func() *store { other, _ := openTestStore(t, dir); return other }()} {
		if got := rtModel(t, reader, id); !slices.Equal(got, rtPriorLines) {
			t.Errorf("the model reads %q", got)
		}
		shown := shownMessages(t, reader, id)
		if got := rtLines(shown); !slices.Equal(got, shownLines) {
			t.Fatalf("the user is shown %q", got)
		}
		refused := shown[len(shown)-1]
		if refused.GetId() != run[0].GetId() || refused.GetRefused() != rtNotice || !refused.GetCompacted() || refused.GetRemoved() {
			t.Errorf("the refused ask reads %v", refused)
		}
	}
	if n := turnRewinds(t, st, id); n != before+1 {
		t.Errorf("the session counts %d rewinds, want %d", n, before+1)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 0 {
		t.Errorf("the session counts %d messages and %d tool calls, want 2 and 0", messages, calls)
	}
	var metadata string
	if err := st.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT display_metadata FROM messages WHERE id = ?`, run[0].GetId()).Scan(&metadata)
	}); err != nil {
		t.Fatal(err)
	}
	if metadata != `{"kept":1,"content_refused":{"notice":"`+rtNotice+`"}}` {
		t.Errorf("the refused ask keeps the display metadata %s", metadata)
	}
	if notes, err := st.Notes(ctx, id); err != nil || len(notes) != 1 || notes[0].After != run[0].GetId() {
		t.Errorf("the notice of the turn is placed at %v (%v), want after the refused ask %d", notes, err, run[0].GetId())
	}
	if all := rowsAll(t, st, id); !all[3].GetRemoved() || !all[4].GetRemoved() {
		t.Errorf("the tool round of the refused turn is not kept rewound: %q", rtLines(all))
	}
}

// The boundary starts the refused turn even when a later user row, such as guidance sent during the turn, is the newest turn, so the
// whole run leaves the model. Without a boundary the newest user turn is the start, and the original ask stays in what the model reads
// (upstream test_the_boundary_row_is_the_target_not_the_newest_user_row, test_without_a_boundary_the_newest_user_turn_is_the_target,
// test_retention_targets_the_boundary_not_the_newest_turn, test_without_the_boundary_the_newest_turn_guess_leaves_the_run_live)
func TestRetainRefusedStartsAtTheBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	list := func() []*sessionsv1.Message {
		return append(append(rtPrior(), rtRun()...), plainMessage(sessionsv1.Role_ROLE_USER, "actually, do this instead"))
	}
	bounded := list()
	id := rtSession(t, st, bounded...)
	if retained, err := st.RetainRefused(ctx, id, bounded[2].GetId(), rtNotice); err != nil || !retained {
		t.Fatalf("the refused turn was not retained: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("with the boundary the model reads %q", got)
	}
	if got := rtLines(shownMessages(t, st, id)); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:"+sessions.RefusedKind)) {
		t.Errorf("with the boundary the user is shown %q", got)
	}

	newest := list()
	id = rtSession(t, st, newest...)
	if retained, err := st.RetainRefused(ctx, id, 0, rtNotice); err != nil || !retained {
		t.Fatalf("the newest turn was not retained: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:", "assistant::", "tool:ran:")) {
		t.Errorf("without a boundary the model reads %q", got)
	}
	shown := shownMessages(t, st, id)
	if last := shown[len(shown)-1]; last.GetId() != newest[5].GetId() || last.GetDisplay() != sessions.RefusedKind || last.GetRefused() != rtNotice {
		t.Errorf("without a boundary the user is shown %q last", rtLines(shown))
	}
}

// A boundary that is no active user row of the session, a row that does not exist, an assistant row and a row a rewind took back, does not
// fail the retention: the newest user turn is the start (upstream test_a_boundary_that_is_not_an_active_user_row_falls_back_to_the_newest_turn,
// test_a_bad_boundary_falls_back_to_the_newest_turn)
func TestRetainRefusedFallsBackFromABoundaryThatIsNoActiveUserRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, kind := range []string{"missing", "assistant", "rewound"} {
		t.Run(kind, func(t *testing.T) {
			list := append(rtPrior(), plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"))
			id := rtSession(t, st, list...)
			start := list[2].GetId()
			var boundary int64
			switch kind {
			case "missing":
				boundary = start + 999999
			case "assistant":
				boundary = list[1].GetId()
			case "rewound":
				if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); err != nil {
					t.Fatal(err)
				}
				again := plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask")
				if err := st.Append(ctx, id, again); err != nil {
					t.Fatal(err)
				}
				boundary, start = start, again.GetId()
			}
			if retained, err := st.RetainRefused(ctx, id, boundary, rtNotice); err != nil || !retained {
				t.Fatalf("the refused turn was not retained: %v %v", retained, err)
			}
			if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
				t.Errorf("the model reads %q", got)
			}
			shown := shownMessages(t, st, id)
			if last := shown[len(shown)-1]; last.GetId() != start || last.GetDisplay() != sessions.RefusedKind || last.GetText() != "the blocked ask" {
				t.Errorf("the user is shown %q last, want the ask %d refused", rtLines(shown), start)
			}
		})
	}
}

// A start icebath wrote, such as a hidden prompt, leaves what the model reads with the run it started and is not shown as a message of the
// user's. The notices told during the turn go after the last message kept (upstream test_an_internal_boundary_row_leaves_the_model_with_its_run)
func TestRetainRefusedHidesAStartIcebathWrote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	internal := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "[internal] background work finished", Display: "hidden"}
	list := append(rtPrior(), internal, callMessage("t1", "{}"), resultMessage("t1", "ran"))
	id := rtSession(t, st, list...)
	if err := st.Note(ctx, id, list[4].GetId(), "Trying a fallback model."); err != nil {
		t.Fatal(err)
	}
	if retained, err := st.RetainRefused(ctx, id, internal.GetId(), rtNotice); err != nil || !retained {
		t.Fatalf("the refused turn was not retained: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("the model reads %q", got)
	}
	if got := rtLines(shownMessages(t, st, id)); !slices.Equal(got, rtPriorLines) {
		t.Errorf("the user is shown %q", got)
	}
	if all := rowsAll(t, st, id); !all[2].GetRemoved() || all[2].GetDisplay() != "hidden" || all[2].GetRefused() != "" {
		t.Errorf("the hidden start is stored as %v", all[2])
	}
	if notes, err := st.Notes(ctx, id); err != nil || len(notes) != 1 || notes[0].After != internal.GetId()-1 {
		t.Errorf("the notice of the turn is placed at %v (%v), want after %d", notes, err, internal.GetId()-1)
	}
	if n := turnRewinds(t, st, id); n != 1 {
		t.Errorf("the session counts %d rewinds", n)
	}
}

// A session without a user turn has nothing to retain: the verb answers false and writes nothing, and so does a session the store does not
// have. A blank notice refuses with invalid_params before anything is read (upstream test_nothing_to_retain_without_a_user_turn,
// test_retain_reports_false_without_a_user_turn)
func TestRetainRefusedWithoutAUserTurnWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := rtSession(t, st, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a greeting"))
	for _, session := range []string{id, rtSession(t, st), "nobody"} {
		if retained, err := st.RetainRefused(ctx, session, 0, rtNotice); err != nil || retained {
			t.Errorf("the session %s without a user turn answered %v %v", session, retained, err)
		}
	}
	if got := rtModel(t, st, id); !slices.Equal(got, []string{"assistant:a greeting:"}) || turnRewinds(t, st, id) != 0 {
		t.Errorf("the model reads %q after %d rewinds", got, turnRewinds(t, st, id))
	}
	asked := rtSession(t, st, append(rtPrior(), plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"))...)
	retained, err := st.RetainRefused(ctx, asked, 0, " \n")
	refusedWith(t, err, fault.ReasonInvalidParams, "a blank notice")
	if refusal, _ := fault.Refused(err); retained || refusal.Field != "notice" {
		t.Errorf("a blank notice answered %v with the field %q", retained, refusal.Field)
	}
	if got := rtModel(t, st, asked); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:")) {
		t.Errorf("a blank notice left the model reading %q", got)
	}
}

// The retention refuses and changes nothing under a live turn lease, when the active rows changed after the read, and in a session a summary
// ended (upstream test_a_live_turn_lease_refuses_and_changes_nothing)
func TestRetainRefusedRefusesUnderTheGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	list := append(rtPrior(), plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"))
	id := rtSession(t, st, list...)
	model, shown := rtModel(t, st, id), rtLines(shownMessages(t, st, id))
	unchanged := func(what string) {
		t.Helper()
		if got, now := rtModel(t, st, id), rtLines(shownMessages(t, st, id)); !slices.Equal(got, model) || !slices.Equal(now, shown) ||
			turnRewinds(t, st, id) != 0 {
			t.Errorf("%s left the model reading %q and the user shown %q", what, got, now)
		}
	}
	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	if retained, err := st.RetainRefused(ctx, id, list[2].GetId(), rtNotice); retained || !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("a retention under a live turn lease answered %v %v", retained, err)
	}
	unchanged("a live turn lease")
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	var refused *fault.RewindRefused
	if err := st.write(ctx, func(tx *sql.Tx) error {
		return st.retainIn(ctx, tx, id, list[2].GetId(), rowIDList(list[:2]), rtNotice)
	}); !errors.As(err, &refused) || refused.Reason != fault.RewindHistoryChanged {
		t.Errorf("a write after the active rows changed answered %v", err)
	}
	unchanged("a change of the active rows")
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if retained, err := st.RetainRefused(ctx, id, list[2].GetId(), rtNotice); retained || !errors.As(err, &closed) || closed.Tip != id {
		t.Errorf("a retention in a session a summary ended answered %v %v", retained, err)
	}
	unchanged("a session a summary ended")
}

// A summary carrier that starts the refused turn keeps its handoff as a hidden row the model reads, and the user is shown the carrier once
// as refused, which unwrapped for display still says the ask and keeps the refused kind, also in a store opened anew (upstream
// test_a_carrier_head_keeps_its_handoff_and_shows_once_as_refused, test_a_refused_carrier_unwrapped_for_display_keeps_its_refused_tag,
// test_retention_of_a_carrier_keeps_the_refused_label_on_reload)
func TestRetainRefusedKeepsTheHandoffOfACarrier(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	handoff := contexts.Handoff + " earlier turns\n\n" + contexts.TaskHeading + "\nold task\n\n" + contexts.EndMarker
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "the refused ask", Summary: true,
		Sent: contexts.PriorHeader + "\nthe refused ask\n\n" + contexts.Delimiter + "\n\n" + handoff}
	list := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "older ask"), callMessage("c1", "{}"), resultMessage("c1", "ok"), carrier,
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "failed")}
	id := rtSession(t, st, list...)
	if retained, err := st.RetainRefused(ctx, id, carrier.GetId(), rtNotice); err != nil || !retained {
		t.Fatalf("the refused turn was not retained: %v %v", retained, err)
	}
	other, _ := openTestStore(t, dir)
	model, err := other.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(model) != 4 || !slices.Equal(rowIDList(model[:3]), rowIDList(list[:3])) {
		t.Fatalf("the model reads %q", rtLines(model))
	}
	if kept := model[3]; kept.GetText() != handoff || !kept.GetSummary() || !kept.GetModelOnly() || kept.GetDisplay() != "hidden" ||
		strings.Contains(contexts.Text(kept), "the refused ask") || kept.GetId() <= carrier.GetId() {
		t.Errorf("the kept handoff is stored as %v", kept)
	}
	var refused []*sessionsv1.Message
	for _, m := range shownMessages(t, other, id) {
		if m.GetDisplay() == sessions.RefusedKind {
			refused = append(refused, m)
		}
	}
	if len(refused) != 1 || refused[0].GetId() != carrier.GetId() || refused[0].GetText() != "the refused ask" || refused[0].GetRefused() != rtNotice {
		t.Fatalf("the user is shown the refused rows %q", rtLines(refused))
	}
	if unwrapped := contexts.Unwrap(refused[0]); contexts.Text(unwrapped) != "the refused ask" || unwrapped.GetDisplay() != sessions.RefusedKind {
		t.Errorf("the refused carrier unwraps to %q of the kind %q", contexts.Text(unwrapped), unwrapped.GetDisplay())
	}
}

// When the model reads a copy of the start that only the model sees, such as a message a prune rewrote, the folded row that showed the
// message to the user is the one shown again as refused, and the start itself stays rewound
func TestRetainRefusedShowsTheFoldedRowOfAPrunedMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	list := append(rtPrior(), plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "partial"))
	id := rtSession(t, st, list...)
	ask := list[2].GetId()
	var twin int64
	if err := st.write(ctx, func(tx *sql.Tx) error {
		var err error
		if twin, err = cloneMessageRow(ctx, tx, ask, id, false, true, true); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE messages SET model_only = 1 WHERE id = ?`, ask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if shown := shownMessages(t, st, id); shown[2].GetId() != twin {
		t.Fatalf("before the retention the user is shown the rows %v, want the twin %d for the ask", rowIDList(shown), twin)
	}
	if retained, err := st.RetainRefused(ctx, id, ask, rtNotice); err != nil || !retained {
		t.Fatalf("the refused turn was not retained: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("the model reads %q", got)
	}
	shown := shownMessages(t, st, id)
	if len(shown) != 3 || shown[2].GetId() != twin || shown[2].GetDisplay() != sessions.RefusedKind || shown[2].GetRefused() != rtNotice {
		t.Errorf("the user is shown %q (rows %v)", rtLines(shown), rowIDList(shown))
	}
	for _, m := range rowsAll(t, st, id) {
		if m.GetId() == ask && (!m.GetRemoved() || m.GetDisplay() != "" || m.GetRefused() != "") {
			t.Errorf("the start is stored as %v", m)
		}
	}
}
