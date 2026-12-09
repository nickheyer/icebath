package sessions

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The guards of a transcript rewrite inside an admission refuse a session a summary ended with *fault.CompressionClosed naming the tip
// of its line of summaries, and a session the store does not have as not_found. A session whose end reason names a summary without an end
// time is not ended, so the guards let the rewrite go on (upstream _ended_by_compression, read by _check_transcript_write_guards)
func TestLedgerGuardsReadTheSummaryEndWithItsTime(t *testing.T) {
	st, _, _, session := admOpen(t)
	ctx := t.Context()
	guards := func(id string) error {
		return st.write(ctx, func(tx *sql.Tx) error { return st.ledgerGuards(ctx, tx, id) })
	}
	if err := guards(session); err != nil {
		t.Fatalf("the guards of an open session answered %v", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, session)
	var closed *fault.CompressionClosed
	if err := guards(session); !errors.As(err, &closed) || closed.Session != session || closed.Tip != session {
		t.Fatalf("the guards of a session a summary ended answered %v", err)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = NULL WHERE id = ?`, session)
	if err := guards(session); err != nil {
		t.Fatalf("the guards of a session whose summary end has no time answered %v", err)
	}
	if refusal, ok := fault.Refused(guards("missing")); !ok || refusal.Reason != fault.ReasonNotFound {
		t.Errorf("the guards of a missing session answered %v", refusal)
	}
}
