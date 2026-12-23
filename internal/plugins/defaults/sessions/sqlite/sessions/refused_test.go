package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rtNotice is the refusal notice used across tests.
const rtNotice = "refused: try a different query"

// rtSession creates a test session owned by this process and appends list if non-empty.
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

// rtPrior returns a completed user/assistant exchange.
func rtPrior() []*sessionsv1.Message {
	return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "hello"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "hi there")}
}

// rtRun returns a refused turn sequence: user ask, tool call, and tool result.
func rtRun() []*sessionsv1.Message {
	return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"), callMessage("t1", "{}"), resultMessage("t1", "ran")}
}

// rtLines formats messages as role:text:display.
func rtLines(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = roles()[m.GetRole()] + ":" + m.GetText() + ":" + m.GetDisplay()
	}
	return out
}

// rtModel returns formatted model-view lines for a session.
func rtModel(t *testing.T, st *store, id string) []string {
	t.Helper()
	list, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	return rtLines(list)
}

// rtPriorLines is the formatted output of rtPrior.
var rtPriorLines = []string{"user:hello:", "assistant:hi there:"}

// RetainRefused atomically removes the refused turn from model history while keeping the ask on display
// with RefusedKind, preserving existing display_metadata, incrementing rewind counts, retaining notes, and persisting across store reopen.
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
		t.Fatalf("RetainRefused failed: %v %v", retained, err)
	}
	shownLines := append(slices.Clone(rtPriorLines), "user:the blocked ask:"+sessions.RefusedKind)
	for _, reader := range []*store{st, func() *store { other, _ := openTestStore(t, dir); return other }()} {
		if got := rtModel(t, reader, id); !slices.Equal(got, rtPriorLines) {
			t.Errorf("model view = %q", got)
		}
		shown := shownMessages(t, reader, id)
		if got := rtLines(shown); !slices.Equal(got, shownLines) {
			t.Fatalf("display view = %q", got)
		}
		refused := shown[len(shown)-1]
		if refused.GetId() != run[0].GetId() || refused.GetRefused() != rtNotice || !refused.GetCompacted() || refused.GetRemoved() {
			t.Errorf("unexpected refused row: %v", refused)
		}
	}
	if n := turnRewinds(t, st, id); n != before+1 {
		t.Errorf("rewind count = %d, want %d", n, before+1)
	}
	if messages, calls := rowsCounts(t, st, id); messages != 2 || calls != 0 {
		t.Errorf("counts = %d messages, %d tool calls, want 2 and 0", messages, calls)
	}
	var metadata string
	if err := st.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT display_metadata FROM messages WHERE id = ?`, run[0].GetId()).Scan(&metadata)
	}); err != nil {
		t.Fatal(err)
	}
	if metadata != `{"kept":1,"content_refused":{"notice":"`+rtNotice+`"}}` {
		t.Errorf("display_metadata = %s", metadata)
	}
	if notes, err := st.Notes(ctx, id); err != nil || len(notes) != 1 || notes[0].After != run[0].GetId() {
		t.Errorf("notes = %v (%v), want after %d", notes, err, run[0].GetId())
	}
	if all := rowsAll(t, st, id); !all[3].GetRemoved() || !all[4].GetRemoved() {
		t.Errorf("tool rows were not rewound: %q", rtLines(all))
	}
}

// Explicit boundary takes precedence over newer user rows; without a boundary, only the latest user turn is removed.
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
		t.Fatalf("RetainRefused failed: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("model view with boundary = %q", got)
	}
	if got := rtLines(shownMessages(t, st, id)); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:"+sessions.RefusedKind)) {
		t.Errorf("display view with boundary = %q", got)
	}

	newest := list()
	id = rtSession(t, st, newest...)
	if retained, err := st.RetainRefused(ctx, id, 0, rtNotice); err != nil || !retained {
		t.Fatalf("RetainRefused without boundary failed: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:", "assistant::", "tool:ran:")) {
		t.Errorf("model view without boundary = %q", got)
	}
	shown := shownMessages(t, st, id)
	if last := shown[len(shown)-1]; last.GetId() != newest[5].GetId() || last.GetDisplay() != sessions.RefusedKind || last.GetRefused() != rtNotice {
		t.Errorf("unexpected last displayed row: %q", rtLines(shown))
	}
}

// A boundary that is missing, non-user, or already rewound falls back to the latest active user turn.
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
				t.Fatalf("RetainRefused failed: %v %v", retained, err)
			}
			if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
				t.Errorf("model view = %q", got)
			}
			shown := shownMessages(t, st, id)
			if last := shown[len(shown)-1]; last.GetId() != start || last.GetDisplay() != sessions.RefusedKind || last.GetText() != "the blocked ask" {
				t.Errorf("display view = %q, want refused row %d", rtLines(shown), start)
			}
		})
	}
}

// Hidden internal starts written by icebath are removed from both model and display views,
// with turn notes attached after the last remaining message.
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
		t.Fatalf("RetainRefused failed: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("model view = %q", got)
	}
	if got := rtLines(shownMessages(t, st, id)); !slices.Equal(got, rtPriorLines) {
		t.Errorf("display view = %q", got)
	}
	if all := rowsAll(t, st, id); !all[2].GetRemoved() || all[2].GetDisplay() != "hidden" || all[2].GetRefused() != "" {
		t.Errorf("unexpected hidden row state: %v", all[2])
	}
	if notes, err := st.Notes(ctx, id); err != nil || len(notes) != 1 || notes[0].After != internal.GetId()-1 {
		t.Errorf("notes = %v (%v), want after %d", notes, err, internal.GetId()-1)
	}
	if n := turnRewinds(t, st, id); n != 1 {
		t.Errorf("rewind count = %d, want 1", n)
	}
}

// Sessions without user turns return false without side effects; blank notices return invalid_params before reads.
func TestRetainRefusedWithoutAUserTurnWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := rtSession(t, st, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a greeting"))
	for _, session := range []string{id, rtSession(t, st), "nobody"} {
		if retained, err := st.RetainRefused(ctx, session, 0, rtNotice); err != nil || retained {
			t.Errorf("RetainRefused(%s) = %v %v, want false nil", session, retained, err)
		}
	}
	if got := rtModel(t, st, id); !slices.Equal(got, []string{"assistant:a greeting:"}) || turnRewinds(t, st, id) != 0 {
		t.Errorf("unexpected state: model=%q rewinds=%d", got, turnRewinds(t, st, id))
	}
	asked := rtSession(t, st, append(rtPrior(), plainMessage(sessionsv1.Role_ROLE_USER, "the blocked ask"))...)
	retained, err := st.RetainRefused(ctx, asked, 0, " \n")
	refusedWith(t, err, fault.ReasonInvalidParams, "blank notice")
	if refusal, _ := fault.Refused(err); retained || refusal.Field != "notice" {
		t.Errorf("blank notice returned %v with field %q", retained, refusal.Field)
	}
	if got := rtModel(t, st, asked); !slices.Equal(got, append(slices.Clone(rtPriorLines), "user:the blocked ask:")) {
		t.Errorf("blank notice modified model view: %q", got)
	}
}

// RetainRefused leaves state unchanged when blocked by a live turn lease, concurrent active-row changes, or a compressed session.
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
			t.Errorf("%s modified state: model=%q display=%q", what, got, now)
		}
	}
	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("failed to acquire turn lease: %v", err)
	}
	if retained, err := st.RetainRefused(ctx, id, list[2].GetId(), rtNotice); retained || !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("retain under live turn lease returned %v %v", retained, err)
	}
	unchanged("live turn lease")
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	var refused *fault.RewindRefused
	if err := st.write(ctx, func(tx *sql.Tx) error {
		return st.retainIn(ctx, tx, id, list[2].GetId(), rowIDList(list[:2]), rtNotice)
	}); !errors.As(err, &refused) || refused.Reason != fault.RewindHistoryChanged {
		t.Errorf("retain after active-row mismatch returned %v", err)
	}
	unchanged("active-row change")
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if retained, err := st.RetainRefused(ctx, id, list[2].GetId(), rtNotice); retained || !errors.As(err, &closed) || closed.Tip != id {
		t.Errorf("retain in compression-closed session returned %v %v", retained, err)
	}
	unchanged("compression-closed session")
}

// When a summary carrier starts the refused turn, its handoff survives as a model-only hidden row while the user sees the ask as refused.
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
		t.Fatalf("RetainRefused failed: %v %v", retained, err)
	}
	other, _ := openTestStore(t, dir)
	model, err := other.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(model) != 4 || !slices.Equal(rowIDList(model[:3]), rowIDList(list[:3])) {
		t.Fatalf("model view = %q", rtLines(model))
	}
	if kept := model[3]; kept.GetText() != handoff || !kept.GetSummary() || !kept.GetModelOnly() || kept.GetDisplay() != "hidden" ||
		strings.Contains(contexts.Text(kept), "the refused ask") || kept.GetId() <= carrier.GetId() {
		t.Errorf("unexpected preserved handoff row: %v", kept)
	}
	var refused []*sessionsv1.Message
	for _, m := range shownMessages(t, other, id) {
		if m.GetDisplay() == sessions.RefusedKind {
			refused = append(refused, m)
		}
	}
	if len(refused) != 1 || refused[0].GetId() != carrier.GetId() || refused[0].GetText() != "the refused ask" || refused[0].GetRefused() != rtNotice {
		t.Fatalf("unexpected displayed refused rows: %q", rtLines(refused))
	}
	if unwrapped := contexts.Unwrap(refused[0]); contexts.Text(unwrapped) != "the refused ask" || unwrapped.GetDisplay() != sessions.RefusedKind {
		t.Errorf("unwrapped refused carrier = %q display=%q", contexts.Text(unwrapped), unwrapped.GetDisplay())
	}
}

// When the model reads a model-only pruned copy of the start, its folded display twin becomes refused while the start row is rewound.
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
		t.Fatalf("pre-retention display IDs = %v, want twin %d", rowIDList(shown), twin)
	}
	if retained, err := st.RetainRefused(ctx, id, ask, rtNotice); err != nil || !retained {
		t.Fatalf("RetainRefused failed: %v %v", retained, err)
	}
	if got := rtModel(t, st, id); !slices.Equal(got, rtPriorLines) {
		t.Errorf("model view = %q", got)
	}
	shown := shownMessages(t, st, id)
	if len(shown) != 3 || shown[2].GetId() != twin || shown[2].GetDisplay() != sessions.RefusedKind || shown[2].GetRefused() != rtNotice {
		t.Errorf("display view = %q (ids %v)", rtLines(shown), rowIDList(shown))
	}
	for _, m := range rowsAll(t, st, id) {
		if m.GetId() == ask && (!m.GetRemoved() || m.GetDisplay() != "" || m.GetRefused() != "") {
			t.Errorf("unexpected start row state: %v", m)
		}
	}
}
