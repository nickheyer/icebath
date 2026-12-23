package sessions

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// ledgerGuards refuses compression-closed sessions (only when ended_at is set) with *fault.CompressionClosed
// and missing sessions with sessions.ErrNotFound.
func TestLedgerGuardsReadTheSummaryEndWithItsTime(t *testing.T) {
	t.Parallel()
	st, _, _, session := admOpen(t)
	ctx := t.Context()
	guards := func(id string) error {
		return st.write(ctx, func(tx *sql.Tx) error { return st.ledgerGuards(ctx, tx, id) })
	}
	if err := guards(session); err != nil {
		t.Fatalf("open session guards failed: %v", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, session)
	var closed *fault.CompressionClosed
	if err := guards(session); !errors.As(err, &closed) || closed.Session != session || closed.Tip != session {
		t.Fatalf("compression-closed session guards returned %v, want *fault.CompressionClosed", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = NULL WHERE id = ?`, session)
	if err := guards(session); err != nil {
		t.Fatalf("guards for compression reason without ended_at failed: %v", err)
	}
	if err := guards("missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("missing session guards returned %v, want ErrNotFound", err)
	}
}
