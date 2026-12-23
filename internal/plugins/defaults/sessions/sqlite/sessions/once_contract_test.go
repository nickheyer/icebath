package sessions

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Verify AppendOnce searches only compression-ended ancestors and ignores open or non-compression parents.
func TestAppendOnceSearchesOnlyTheSummaryAncestors(t *testing.T) {
	t.Parallel()
	st, grand := pruneOwned(t)
	parent, child, leaf := ownedTestSession(t, st), ownedTestSession(t, st), ownedTestSession(t, st)
	for _, edge := range [][2]string{{parent, grand}, {child, parent}, {leaf, child}} {
		rowsExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = ? WHERE id = ?`, edge[1], sessions.RelationContinuation, edge[0])
	}
	open, err := sessions.DeliveryKey("d-open", "")
	if err != nil {
		t.Fatal(err)
	}
	inParent, stored := onceStored(t, st, parent, open, "unit")
	if !stored {
		t.Fatal("delivery was not stored in parent")
	}
	if inChild, stored := onceStored(t, st, child, open, "unit"); !stored || inChild == inParent {
		t.Errorf("child of open parent returned %d, %v; want new row", inChild, stored)
	}
	deep, err := sessions.DeliveryKey("d-deep", "")
	if err != nil {
		t.Fatal(err)
	}
	inGrand, stored := onceStored(t, st, grand, deep, "unit")
	if !stored {
		t.Fatal("delivery was not stored in grandparent")
	}
	for _, id := range []string{grand, parent} {
		rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	}
	if row, stored := onceStored(t, st, child, deep, "unit"); stored || row != inGrand {
		t.Errorf("child behind two compression boundaries returned %d, %v; want %d", row, stored, inGrand)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndIdle, child)
	if row, stored := onceStored(t, st, leaf, deep, "unit"); !stored || row == inGrand {
		t.Errorf("child of idle-ended parent returned %d, %v; want new row", row, stored)
	}
}
