package sessions

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// A detached result is looked for only over compression edges: a parent that is still open, or that ended for another reason, is not
// searched and the child stores its own row, while a grandparent behind two summaries is searched (upstream
// test_append_delegation_delivery_searches_only_compression_ancestors)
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
		t.Fatal("the delivery was not stored in the parent")
	}
	if inChild, stored := onceStored(t, st, child, open, "unit"); !stored || inChild == inParent {
		t.Errorf("the child of an open parent answered %d, %v, want a row of its own", inChild, stored)
	}
	deep, err := sessions.DeliveryKey("d-deep", "")
	if err != nil {
		t.Fatal(err)
	}
	inGrand, stored := onceStored(t, st, grand, deep, "unit")
	if !stored {
		t.Fatal("the delivery was not stored in the grandparent")
	}
	for _, id := range []string{grand, parent} {
		rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	}
	if row, stored := onceStored(t, st, child, deep, "unit"); stored || row != inGrand {
		t.Errorf("the child behind two summaries answered %d, %v, want the grandparent's row %d", row, stored, inGrand)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndIdle, child)
	if row, stored := onceStored(t, st, leaf, deep, "unit"); !stored || row == inGrand {
		t.Errorf("the child of a parent that ended idle answered %d, %v, want a row of its own", row, stored)
	}
}
