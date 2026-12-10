package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The newest turn rewinds with the history before it, whose rows keep their ids and versions, and a count back past the oldest turn
// rewinds from the oldest one. Each rewind counts once, and a session with no turn left has nothing to rewind (upstream
// test_rewind_user_turn_addresses_the_ordinal_over_the_active_projection)
func TestRewindTurnCountsBackFromTheNewestTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.LiveText != "u3" || done.Rewound != 2 || done.Undone != 1 || !slices.Equal(rowIDList(done.Prefix), rowIDList(list[:4])) {
		t.Fatalf("the rewind of the newest turn answered %+v", done)
	}
	for _, m := range done.Prefix {
		if m.GetVersion() == "" {
			t.Errorf("the history before the turn holds the row %d without its version", m.GetId())
		}
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"u1", "a1", "u2", "a2"}) {
		t.Errorf("after the rewind the model reads %q", got)
	}
	done, err = st.RewindTurn(ctx, id, -5, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.LiveText != "u1" || done.Undone != 2 || done.Rewound != 4 || len(done.Prefix) != 0 {
		t.Fatalf("the rewind past the oldest turn answered %+v", done)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 0 || turnRewinds(t, st, id) != 2 {
		t.Errorf("after both rewinds the active rows are %v (%v) with %d rewinds counted", ids, err, turnRewinds(t, st, id))
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("a rewind with no turn left answered %v", err)
	}
}

// A turn stored with spaces around its text rewinds, with and without the history a run holds, which a load reads without those spaces
// (upstream test_rewind_user_turn_accepts_stored_text_the_projection_sanitizes)
func TestRewindTurnTakesATurnStoredWithSpaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "  hello  "), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "hi"))
	warm := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "  hello  "), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "hi")}
	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: warm})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(done.LiveText) != "hello" || done.Rewound != 2 || len(done.Prefix) != 0 {
		t.Errorf("the rewind answered %+v", done)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "  again  ")); err != nil {
		t.Fatal(err)
	}
	if done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); err != nil || done.Rewound != 1 {
		t.Errorf("the rewind without a held history answered %+v, %v", done, err)
	}
}

// A turn past the newest one, a plain turn asked for as a summary carrier, a retry of a turn that carries a picture and a session the
// store does not have refuse the rewind, and each refusal leaves the transcript and the rewind count alone (upstream
// test_rewind_user_turn_refusals_write_nothing)
func TestRewindTurnRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	picture := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if err := st.Append(ctx, id, picture); err != nil {
		t.Fatal(err)
	}
	active := append(rowIDList(list), picture.GetId())
	for _, c := range []struct {
		session string
		ordinal int
		ask     sessions.RewindAsk
	}{{id, 4, sessions.RewindAsk{}}, {id, -1, sessions.RewindAsk{Composite: true}}, {"nobody", -1, sessions.RewindAsk{}}} {
		if _, err := st.RewindTurn(ctx, c.session, c.ordinal, c.ask); !errors.Is(err, sessions.ErrRewindTarget) {
			t.Errorf("the rewind of turn %d of %q with %+v answered %v", c.ordinal, c.session, c.ask, err)
		}
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err == nil || errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("a retry of a turn with a picture answered %v", err)
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("a retry of a turn with a picture answered %v, want invalid_params", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, active) || turnRewinds(t, st, id) != 0 {
		t.Errorf("the refused rewinds left the active rows %v (%v) with %d rewinds counted", ids, err, turnRewinds(t, st, id))
	}
}

// The refusals of a rewind come in upstream's order and write nothing: the held history is checked before any lease, a live summary lock
// of any holder before a live turn lease, and both before the end a summary wrote. The checks take no lease or lock from its holder
// (upstream test_rewind_user_turn_refuses_under_a_live_lease_and_on_a_closed_session)
func TestRewindTurnRefusesInTheOrderOfTheGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	locks := st.Coordination()
	unchanged := func(what string) {
		t.Helper()
		if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(list)) || turnRewinds(t, st, id) != 0 {
			t.Errorf("%s left the active rows %v (%v)", what, ids, err)
		}
	}
	if won, err := locks.TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("a rewind under a live turn lease answered %v", err)
	}
	var refused *fault.RewindRefused
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "other")}}); !errors.As(err,
		&refused) || refused.Reason != fault.RewindHistoryChanged {
		t.Errorf("a rewind with a held history that disagrees under a live turn lease answered %v", err)
	}
	if won, err := locks.TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Errorf("a rewind under a live summary lock and a live turn lease answered %v", err)
	}
	unchanged("the rewinds refused for a lease")
	if renewed, err := locks.RefreshTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !renewed {
		t.Errorf("the refusals took the turn lease from its holder: %v, %v", renewed, err)
	}
	if holder, err := locks.CompressionLockHolder(ctx, id); err != nil || holder != "compressor" {
		t.Errorf("the refusals left the summary lock with %q (%v)", holder, err)
	}
	if err := locks.ReleaseCompressionLock(ctx, id, "compressor"); err != nil {
		t.Fatal(err)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("a rewind of a session a summary ended under a live turn lease answered %v", err)
	}
	if err := locks.ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	var closed *fault.CompressionClosed
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Errorf("a rewind of a session a summary ended answered %v", err)
	}
	unchanged("the rewinds refused for the end")
}

// A session removed between the plan and the write refuses the write the way a change of its active rows does, not as a missing target
// or session (upstream test_reference_rewind_user_turn_classifies_the_post_read_refusals, the session discarded between the read and
// the write; its other arms are pinned by TestRewindWriteHoldsWhatThePlanRead)
func TestRewindWriteOfARemovedSessionRefusesAsChanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _ := messagesContractDialogue(t)
	plan, err := st.PlanRewind(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	err = st.write(ctx, func(tx *sql.Tx) error {
		_, _, err := st.rewindIn(ctx, tx, id, plan, false)
		return err
	})
	var refused *fault.RewindRefused
	if !errors.As(err, &refused) || refused.Reason != fault.RewindHistoryChanged || refused.Session != id {
		t.Errorf("the write of a rewind of a removed session answered %v", err)
	}
}

// A turn lease whose time ran out does not refuse a rewind: the rewind removes it and goes on, and its holder can't renew it any more
// (upstream test_rewind_user_turn_reclaims_a_stale_turn_lease_and_proceeds)
func TestRewindTurnRemovesATurnLeaseWhoseTimeRanOut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _ := messagesContractDialogue(t)
	locks := st.Coordination()
	if won, err := locks.TryTurnLease(ctx, id, "dead-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	rowsExec(t, st, `UPDATE session_turn_leases SET expires_at = 1 WHERE holder = ?`, "dead-turn")
	if done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); err != nil || done.Rewound != 2 {
		t.Fatalf("a rewind past a turn lease whose time ran out answered %+v, %v", done, err)
	}
	if renewed, err := locks.RefreshTurnLease(ctx, id, "dead-turn", time.Minute, time.Second); err != nil || renewed {
		t.Errorf("the holder of the removed lease renewed it: %v, %v", renewed, err)
	}
}
