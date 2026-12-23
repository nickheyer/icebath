package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// RewindTurn indexes user turns from the newest active turn and clamps negative ordinals to the oldest turn.
func TestRewindTurnCountsBackFromTheNewestTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.LiveText != "u3" || done.Rewound != 2 || done.Undone != 1 || !slices.Equal(rowIDList(done.Prefix), rowIDList(list[:4])) {
		t.Fatalf("RewindTurn(-1) = %+v", done)
	}
	for _, m := range done.Prefix {
		if m.GetVersion() == "" {
			t.Errorf("prefix row %d missing version", m.GetId())
		}
	}
	if got := rowsTexts(messagesContractModel(t, st, id)); !slices.Equal(got, []string{"u1", "a1", "u2", "a2"}) {
		t.Errorf("model view after rewind = %q", got)
	}
	done, err = st.RewindTurn(ctx, id, -5, sessions.RewindAsk{})
	if err != nil {
		t.Fatal(err)
	}
	if done.LiveText != "u1" || done.Undone != 2 || done.Rewound != 4 || len(done.Prefix) != 0 {
		t.Fatalf("RewindTurn(-5) = %+v", done)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || len(ids) != 0 || turnRewinds(t, st, id) != 2 {
		t.Errorf("active IDs after rewinds = %v (%v), rewind_count=%d", ids, err, turnRewinds(t, st, id))
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("RewindTurn on empty session = %v, want ErrRewindTarget", err)
	}
}

// RewindTurn matches turns that have surrounding whitespace in stored text against sanitized warm history.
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
		t.Errorf("RewindTurn with warm history = %+v", done)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "  again  ")); err != nil {
		t.Fatal(err)
	}
	if done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); err != nil || done.Rewound != 1 {
		t.Errorf("RewindTurn without warm history = %+v, %v", done, err)
	}
}

// Rejected RewindTurn calls leave active messages and rewind_count unchanged.
func TestRewindTurnRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, list := messagesContractDialogue(t)
	img := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "look", Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}}
	if err := st.Append(ctx, id, img); err != nil {
		t.Fatal(err)
	}
	active := append(rowIDList(list), img.GetId())
	for _, c := range []struct {
		session string
		ordinal int
		ask     sessions.RewindAsk
	}{{id, 4, sessions.RewindAsk{}}, {id, -1, sessions.RewindAsk{Composite: true}}, {"nobody", -1, sessions.RewindAsk{}}} {
		if _, err := st.RewindTurn(ctx, c.session, c.ordinal, c.ask); !errors.Is(err, sessions.ErrRewindTarget) {
			t.Errorf("RewindTurn(%q, %d, %+v) = %v, want ErrRewindTarget", c.session, c.ordinal, c.ask, err)
		}
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Retryable: true}); err == nil || errors.Is(err, sessions.ErrRewindTarget) {
		t.Errorf("retry rewind on image turn = %v", err)
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("retry rewind on image turn = %v, want invalid_params", err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, active) || turnRewinds(t, st, id) != 0 {
		t.Errorf("rejected rewinds altered active IDs %v (%v), rewind_count=%d", ids, err, turnRewinds(t, st, id))
	}
}

// RewindTurn checks warm history, compression locks, turn leases, and compressed-session
// status in order without disturbing active locks or leases.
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
		t.Fatalf("TryTurnLease failed: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("rewind under active turn lease = %v", err)
	}
	var refused *fault.RewindRefused
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{Warm: []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "other")}}); !errors.As(err,
		&refused) || refused.Reason != fault.RewindHistoryChanged {
		t.Errorf("mismatched warm history under turn lease = %v", err)
	}
	if won, err := locks.TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("TryCompressionLock failed: %v", err)
	}
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Errorf("rewind under compression lock and turn lease = %v", err)
	}
	unchanged("lease-rejected rewinds")
	if renewed, err := locks.RefreshTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !renewed {
		t.Errorf("turn lease lost after rejected rewind: %v, %v", renewed, err)
	}
	if holder, err := locks.CompressionLockHolder(ctx, id); err != nil || holder != "compressor" {
		t.Errorf("compression lock holder = %q (%v)", holder, err)
	}
	if err := locks.ReleaseCompressionLock(ctx, id, "compressor"); err != nil {
		t.Fatal(err)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Errorf("compressed session under active turn lease = %v", err)
	}
	if err := locks.ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	var closed *fault.CompressionClosed
	if _, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Errorf("rewind on compressed session = %v", err)
	}
	unchanged("compression-rejected rewinds")
}

// Deleting a session between planning and writing reports RewindHistoryChanged rather than missing target.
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
		t.Errorf("rewindIn on deleted session = %v, want RewindHistoryChanged", err)
	}
}

// RewindTurn reclaims expired turn leases and blocks the previous holder from renewing them.
func TestRewindTurnRemovesATurnLeaseWhoseTimeRanOut(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _ := messagesContractDialogue(t)
	locks := st.Coordination()
	if won, err := locks.TryTurnLease(ctx, id, "dead-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("TryTurnLease failed: %v", err)
	}
	rowsExec(t, st, `UPDATE session_turn_leases SET expires_at = 1 WHERE holder = ?`, "dead-turn")
	if done, err := st.RewindTurn(ctx, id, -1, sessions.RewindAsk{}); err != nil || done.Rewound != 2 {
		t.Fatalf("RewindTurn with expired turn lease = %+v, %v", done, err)
	}
	if renewed, err := locks.RefreshTurnLease(ctx, id, "dead-turn", time.Minute, time.Second); err != nil || renewed {
		t.Errorf("reclaimed lease was renewed: %v, %v", renewed, err)
	}
}
