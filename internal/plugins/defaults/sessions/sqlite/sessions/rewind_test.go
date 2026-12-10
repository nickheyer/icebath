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

// turnDialogue stores u1 a1 u2 a2 u3 a3 in a session the test's process runs and returns the session and the messages
func turnDialogue(t *testing.T, st *store) (string, []*sessionsv1.Message) {
	t.Helper()
	id := ownedTestSession(t, st)
	var list []*sessionsv1.Message
	for _, text := range []string{"u1", "a1", "u2", "a2", "u3", "a3"} {
		r := sessionsv1.Role_ROLE_USER
		if text[0] == 'a' {
			r = sessionsv1.Role_ROLE_ASSISTANT
		}
		list = append(list, plainMessage(r, text))
	}
	if err := st.Append(t.Context(), id, list...); err != nil {
		t.Fatal(err)
	}
	return id, list
}

// turnRewinds reads how many rewinds the session counts
func turnRewinds(t *testing.T, st *store, id string) int64 {
	t.Helper()
	var n int64
	if err := st.readRetrying(t.Context(), func(db *sql.DB) error {
		return db.QueryRowContext(t.Context(), `SELECT rewind_count FROM sessions WHERE id = ?`, id).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// turnHeld returns copies of the messages as a run holds them, without the ids and uids the store gave them
func turnHeld(list []*sessionsv1.Message) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, len(list))
	for i, m := range list {
		out[i] = contexts.Copy(m)
		out[i].Id, out[i].Uid, out[i].Version = 0, "", ""
	}
	return out
}

// The plan makes every read and check of a rewind and writes nothing: the target, the active ids and the target text the write holds, the
// history before the turn and the turn itself. A negative ordinal counts back from the newest turn and stops at the oldest, an ordinal past
// the newest turn and a plain turn asked for as a summary carrier are no target, and a retry needs a turn of text alone
func TestPlanRewindReadsWithoutWriting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, list := turnDialogue(t, st)
	plan, err := st.PlanRewind(ctx, id, -2, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Target != list[2].GetId() || !slices.Equal(plan.Active, rowIDList(list)) || plan.Text != "u2" || plan.Ordinal != 1 ||
		!slices.Equal(plan.Users, []int{0, 2, 4}) || plan.Scaffold != nil || plan.LiveText != "u2" || plan.Live.GetText() != "u2" {
		t.Errorf("the plan is %+v", plan)
	}
	if got := rowsTexts(plan.Durable); !slices.Equal(got, []string{"u1", "a1"}) || !slices.Equal(rowsTexts(plan.Prefix), got) {
		t.Errorf("the plan keeps %v and installs %v, want u1 a1", got, rowsTexts(plan.Prefix))
	}
	if retry, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err != nil || retry.LiveText != "u3" || retry.Target != list[4].GetId() {
		t.Errorf("the retry plan sends %q for row %d (%v)", retry.LiveText, retry.Target, err)
	}
	if oldest, err := st.PlanRewind(ctx, id, -10, sessions.RewindAsk{}); err != nil || oldest.Target != list[0].GetId() || oldest.Ordinal != 0 {
		t.Errorf("a count past the oldest turn plans row %d at %d (%v)", oldest.Target, oldest.Ordinal, err)
	}
	for _, c := range []struct {
		ordinal int
		ask     sessions.RewindAsk
	}{{3, sessions.RewindAsk{}}, {0, sessions.RewindAsk{Composite: true}}} {
		if _, err := st.PlanRewind(ctx, id, c.ordinal, c.ask); !errors.Is(err, sessions.ErrRewindTarget) {
			t.Errorf("the plan of turn %d with %+v answered %v", c.ordinal, c.ask, err)
		}
	}
	if _, err := st.PlanRewind(ctx, "nobody", -1, sessions.RewindAsk{}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("the plan in a missing session answered %v", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
		t.Errorf("the plans changed the active rows to %v (%v) or counted a rewind", ids, err)
	}
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if err := st.Append(ctx, id, picture); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err == nil {
		t.Error("a retry of a turn with a picture was planned")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "retry" {
		t.Errorf("a retry of a turn with a picture answered %v", err)
	}
}

// The rewind takes the turn and every later row out of the transcript, keeps them stored and counts the rewind. A held history that has
// another count of turns or another text at the turn refuses before anything is written, and so does a live turn lease and a session a
// summary ended. With Adopt the held history keeps its messages and takes the stored identities
func TestRewindTurnRewindsTheTurnAndEveryLaterRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, list := turnDialogue(t, st)
	edited := turnHeld(list)
	edited[4].Text = "u3 edited"
	for _, warm := range [][]*sessionsv1.Message{turnHeld(list[:4]), edited} {
		var refused *fault.RewindRefused
		if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: warm}); !errors.As(err, &refused) || refused.Reason != fault.RewindHistoryChanged {
			t.Errorf("a disagreeing held history answered %v", err)
		}
	}
	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) || !strings.Contains(err.Error(), "A turn is running") {
		t.Errorf("a rewind under a live turn lease answered %v", err)
	}
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
		t.Fatalf("the refused rewinds changed the active rows to %v (%v)", ids, err)
	}

	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.Rewound != 2 || done.Undone != 1 || done.LiveText != "u3" || !slices.Equal(rowsTexts(done.Prefix), []string{"u1", "a1", "u2", "a2"}) ||
		!slices.Equal(rowIDList(done.Prefix), rowIDList(list[:4])) {
		t.Errorf("the rewind answered %+v", done)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) || turnRewinds(t, st, id) != 1 {
		t.Errorf("the rewind left the active rows %v (%v)", ids, err)
	}
	if all := rowsAll(t, st, id); len(all) != 6 || !all[4].GetRemoved() || !all[5].GetRemoved() {
		t.Errorf("the rewound rows are not kept rewound: %v", rowsTexts(all))
	}

	held := turnHeld(list[:4])
	adopted, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: held, Adopt: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowIDList(adopted.Prefix), rowIDList(list[:2])) || adopted.Prefix[0].GetUid() != list[0].GetUid() || adopted.Undone != 1 {
		t.Errorf("the adopted history reads %v with the uid %q", rowIDList(adopted.Prefix), adopted.Prefix[0].GetUid())
	}
	if held[0].GetId() != 0 {
		t.Error("the rewind stamped the caller's own messages")
	}

	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.As(err, &closed) || closed.Tip != id {
		t.Errorf("a rewind of a session a summary ended answered %v", err)
	}
}

// A summary carrier rewinds with its handoff kept as a hidden row the model reads, at the head of the history to install. The turn is
// what the carrier says besides the handoff, and the history a run holds takes the stored identities, the kept handoff's among them
func TestRewindTurnKeepsTheHandoffOfACarrier(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	handoff := contexts.Handoff + " earlier turns\n\n" + contexts.TaskHeading + "\nwork\n\n" + contexts.EndMarker
	older, olderReply := plainMessage(sessionsv1.Role_ROLE_USER, "older ask"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "older reply")
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "REAL ASK", Summary: true,
		Sent: contexts.PriorHeader + "\nREAL ASK\n\n" + contexts.Delimiter + "\n\n" + handoff}
	failed := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "failed")
	list := []*sessionsv1.Message{older, olderReply, carrier, failed}
	if err := st.Append(ctx, id, list...); err != nil {
		t.Fatal(err)
	}
	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: turnHeld(list), Composite: true, Retryable: true, Adopt: true})
	if err != nil {
		t.Fatal(err)
	}
	if done.LiveText != "REAL ASK" || done.Live.GetText() != "REAL ASK" || done.Live.GetId() != 0 || done.Rewound != 2 || done.Undone != 1 {
		t.Errorf("the carrier rewind answered %+v", done)
	}
	if len(done.Prefix) != 3 {
		t.Fatalf("the history to install is %v", rowsTexts(done.Prefix))
	}
	kept := done.Prefix[2]
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(model); !slices.Equal(got, []int64{older.GetId(), olderReply.GetId(), kept.GetId()}) || kept.GetId() <= carrier.GetId() {
		t.Fatalf("the model reads %v, want the older turn and the kept handoff %d", got, kept.GetId())
	}
	stored := model[2]
	if stored.GetText() != handoff || !stored.GetModelOnly() || !stored.GetSummary() || stored.GetDisplay() != "hidden" || stored.GetUid() != kept.GetUid() {
		t.Errorf("the kept handoff is stored as %v", stored)
	}
	if !slices.Equal(rowIDList(done.Prefix[:2]), []int64{older.GetId(), olderReply.GetId()}) {
		t.Errorf("the held history took the ids %v", rowIDList(done.Prefix))
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"older ask", "older reply"}) {
		t.Errorf("the user is shown %v", got)
	}
	if _, err := st.PlanRewind(ctx, id, 0, sessions.RewindAsk{Composite: true}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("a plain turn asked for as a carrier answered %v", err)
	}
}

// The write holds what the plan read: an active row stored since the plan refuses with the text of the write, a target rewritten since
// refuses as changed, and a plain target the write is told to keep a handoff of is no target. Each refusal leaves the transcript alone
func TestRewindWriteHoldsWhatThePlanRead(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, list := turnDialogue(t, st)
	attempt := func(plan sessions.RewindPlan, keep bool) error {
		return st.write(ctx, func(tx *sql.Tx) error {
			_, _, err := st.rewindIn(ctx, tx, id, plan, keep)
			return err
		})
	}
	plan, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "u4")); err != nil {
		t.Fatal(err)
	}
	var refused *fault.RewindRefused
	if err := attempt(plan, false); !errors.As(err, &refused) || refused.Reason != fault.RewindHistoryChanged ||
		!strings.Contains(err.Error(), "active messages") {
		t.Errorf("a write after a new row answered %v", err)
	}
	if plan, err = st.PlanRewind(ctx, id, -2, sessions.RewindAsk{}); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetUserText(ctx, id, list[4].GetId(), "u3 rewritten", nil); err != nil || !changed {
		t.Fatalf("the target was not rewritten: %v", err)
	}
	if err := attempt(plan, false); !errors.As(err, &refused) || refused.Reason != fault.RewindTargetChanged {
		t.Errorf("a write after the target changed answered %v", err)
	}
	if plan, err = st.PlanRewind(ctx, id, -2, sessions.RewindAsk{}); err != nil {
		t.Fatal(err)
	}
	if err := attempt(plan, true); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("a write that keeps the handoff of a plain turn answered %v", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 7 || turnRewinds(t, st, id) != 0 {
		t.Errorf("the refused writes left the active rows %v (%v)", ids, err)
	}
}

// Rewind runs the guards of a write a turn makes before it reads its target, as upstream's rewind_to_message does: a live turn lease on
// the conversation and another holder's live summary lock refuse and leave the transcript alone, a summary lock whose time ran out is
// removed by the rewind that goes on, and a session a summary ended refuses with the tip to go on in
func TestRewindRefusesUnderTheTurnGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, list := turnDialogue(t, st)
	unchanged := func(what string) {
		t.Helper()
		if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
			t.Errorf("%s left the active rows %v (%v)", what, ids, err)
		}
	}
	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	if _, err := st.Rewind(ctx, id, list[4].GetId()); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("a rewind under a live turn lease answered %v", err)
	}
	unchanged("a rewind under a live turn lease")
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := st.Coordination().TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken: %v", err)
	}
	if _, err := st.Rewind(ctx, id, list[4].GetId()); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Errorf("a rewind under a live summary lock answered %v", err)
	}
	unchanged("a rewind under a live summary lock")
	rowsExec(t, st, `UPDATE compression_locks SET expires_at = 1 WHERE session_id = ?`, id)
	if n, err := st.Rewind(ctx, id, list[4].GetId()); err != nil || n != 2 {
		t.Fatalf("a rewind past a summary lock whose time ran out answered %d, %v", n, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM compression_locks WHERE session_id = ?`, id); n != 0 {
		t.Errorf("the summary lock whose time ran out stays as %d rows", n)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if _, err := st.Rewind(ctx, id, list[2].GetId()); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Errorf("a rewind of a session a summary ended answered %v", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) || turnRewinds(t, st, id) != 1 {
		t.Errorf("the refused rewind left the active rows %v (%v)", ids, err)
	}
}
