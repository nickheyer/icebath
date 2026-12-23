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

// turnDialogue appends u1, a1, u2, a2, u3, a3 to a new owned session.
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

// turnRewinds returns the rewind_count for session id.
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

// turnHeld clones list with IDs, UIDs, and versions cleared, matching in-memory run history.
func turnHeld(list []*sessionsv1.Message) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, len(list))
	for i, m := range list {
		out[i] = contexts.Copy(m)
		out[i].Id, out[i].Uid, out[i].Version = 0, "", ""
	}
	return out
}

// PlanRewind resolves the target turn, active IDs, and prefix without modifying the store.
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
		t.Errorf("plan = %+v", plan)
	}
	if got := rowsTexts(plan.Durable); !slices.Equal(got, []string{"u1", "a1"}) || !slices.Equal(rowsTexts(plan.Prefix), got) {
		t.Errorf("plan durable=%v prefix=%v, want [u1 a1]", got, rowsTexts(plan.Prefix))
	}
	if retry, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err != nil || retry.LiveText != "u3" || retry.Target != list[4].GetId() {
		t.Errorf("retry plan = %q row %d (%v)", retry.LiveText, retry.Target, err)
	}
	if oldest, err := st.PlanRewind(ctx, id, -10, sessions.RewindAsk{}); err != nil || oldest.Target != list[0].GetId() || oldest.Ordinal != 0 {
		t.Errorf("clamped ordinal plan = row %d at %d (%v)", oldest.Target, oldest.Ordinal, err)
	}
	for _, c := range []struct {
		ordinal int
		ask     sessions.RewindAsk
	}{{3, sessions.RewindAsk{}}, {0, sessions.RewindAsk{Composite: true}}} {
		if _, err := st.PlanRewind(ctx, id, c.ordinal, c.ask); !errors.Is(err, sessions.ErrRewindTarget) {
			t.Errorf("PlanRewind(%d, %+v) = %v, want ErrRewindTarget", c.ordinal, c.ask, err)
		}
	}
	if _, err := st.PlanRewind(ctx, "nobody", -1, sessions.RewindAsk{}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("PlanRewind(missing) = %v, want ErrRewindTarget", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
		t.Errorf("PlanRewind mutated active IDs %v (%v) or rewind_count", ids, err)
	}
	img := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if err := st.Append(ctx, id, img); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err == nil {
		t.Error("expected retry plan on image turn to fail")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "retry" {
		t.Errorf("retry plan on image turn = %v, want invalid_params", err)
	}
}

// RewindTurn deactivates the target turn and all later rows, checking warm history, turn leases, and compressed sessions.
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
			t.Errorf("mismatched warm history = %v, want RewindHistoryChanged", err)
		}
	}
	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("TryTurnLease failed: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) || !strings.Contains(err.Error(), "A turn is running") {
		t.Errorf("rewind under active turn lease = %v", err)
	}
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
		t.Fatalf("rejected rewinds altered active IDs %v (%v)", ids, err)
	}

	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.Rewound != 2 || done.Undone != 1 || done.LiveText != "u3" || !slices.Equal(rowsTexts(done.Prefix), []string{"u1", "a1", "u2", "a2"}) ||
		!slices.Equal(rowIDList(done.Prefix), rowIDList(list[:4])) {
		t.Errorf("RewindTurn = %+v", done)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) || turnRewinds(t, st, id) != 1 {
		t.Errorf("active IDs after rewind = %v (%v)", ids, err)
	}
	if all := rowsAll(t, st, id); len(all) != 6 || !all[4].GetRemoved() || !all[5].GetRemoved() {
		t.Errorf("rewound rows not marked removed: %v", rowsTexts(all))
	}

	held := turnHeld(list[:4])
	adopted, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: held, Adopt: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rowIDList(adopted.Prefix), rowIDList(list[:2])) || adopted.Prefix[0].GetUid() != list[0].GetUid() || adopted.Undone != 1 {
		t.Errorf("adopted prefix = %v uid=%q", rowIDList(adopted.Prefix), adopted.Prefix[0].GetUid())
	}
	if held[0].GetId() != 0 {
		t.Error("RewindTurn mutated caller's warm slice")
	}

	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.As(err, &closed) || closed.Tip != id {
		t.Errorf("rewind on compressed session = %v", err)
	}
}

// Rewinding a summary carrier preserves its handoff as a hidden model-only row and restores the user turn.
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
		t.Errorf("carrier rewind = %+v", done)
	}
	if len(done.Prefix) != 3 {
		t.Fatalf("prefix = %v, want 3 messages", rowsTexts(done.Prefix))
	}
	kept := done.Prefix[2]
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(model); !slices.Equal(got, []int64{older.GetId(), olderReply.GetId(), kept.GetId()}) || kept.GetId() <= carrier.GetId() {
		t.Fatalf("model IDs = %v, want older turn and kept handoff %d", got, kept.GetId())
	}
	stored := model[2]
	if stored.GetText() != handoff || !stored.GetModelOnly() || !stored.GetSummary() || stored.GetDisplay() != "hidden" || stored.GetUid() != kept.GetUid() {
		t.Errorf("kept handoff row = %v", stored)
	}
	if !slices.Equal(rowIDList(done.Prefix[:2]), []int64{older.GetId(), olderReply.GetId()}) {
		t.Errorf("prefix IDs = %v", rowIDList(done.Prefix))
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"older ask", "older reply"}) {
		t.Errorf("shown messages = %v", got)
	}
	if _, err := st.PlanRewind(ctx, id, 0, sessions.RewindAsk{Composite: true}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("composite PlanRewind on plain turn = %v, want ErrRewindTarget", err)
	}
}

// rewindIn verifies active rows and target text captured during PlanRewind and aborts cleanly on concurrent changes.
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
		!strings.Contains(err.Error(), "Active session messages") {
		t.Errorf("rewindIn after append = %v", err)
	}
	if plan, err = st.PlanRewind(ctx, id, -2, sessions.RewindAsk{}); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.SetUserText(ctx, id, list[4].GetId(), "u3 rewritten", nil); err != nil || !changed {
		t.Fatalf("SetUserText failed: %v", err)
	}
	if err := attempt(plan, false); !errors.As(err, &refused) || refused.Reason != fault.RewindTargetChanged {
		t.Errorf("rewindIn after target edit = %v", err)
	}
	if plan, err = st.PlanRewind(ctx, id, -2, sessions.RewindAsk{}); err != nil {
		t.Fatal(err)
	}
	if err := attempt(plan, true); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("rewindIn(keep=true) on plain turn = %v, want ErrRewindTarget", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 7 || turnRewinds(t, st, id) != 0 {
		t.Errorf("rejected writes altered active IDs %v (%v)", ids, err)
	}
}

// Rewind enforces turn leases, compression locks, and compressed-session guards before reading the target, reclaiming expired locks.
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
		t.Fatalf("TryTurnLease failed: %v", err)
	}
	if _, err := st.Rewind(ctx, id, list[4].GetId()); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("Rewind under active turn lease = %v", err)
	}
	unchanged("rewind under active turn lease")
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := st.Coordination().TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("TryCompressionLock failed: %v", err)
	}
	if _, err := st.Rewind(ctx, id, list[4].GetId()); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Errorf("Rewind under active compression lock = %v", err)
	}
	unchanged("rewind under active compression lock")
	rowsExec(t, st, `UPDATE compression_locks SET expires_at = 1 WHERE session_id = ?`, id)
	if n, err := st.Rewind(ctx, id, list[4].GetId()); err != nil || n != 2 {
		t.Fatalf("Rewind after expired compression lock = %d, %v", n, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM compression_locks WHERE session_id = ?`, id); n != 0 {
		t.Errorf("expired compression lock retained %d rows", n)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	var closed *fault.CompressionClosed
	if _, err := st.Rewind(ctx, id, list[2].GetId()); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Errorf("Rewind on compressed session = %v", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list[:4])) || turnRewinds(t, st, id) != 1 {
		t.Errorf("rejected Rewind altered active IDs %v (%v)", ids, err)
	}
}
