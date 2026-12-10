package sessions

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// A receipt whose current target a chat lane among the lanes took over is released: its earlier segments take the lane's identity, the
// title follows the head, and the receipt goes. A lane outside the list keeps its receipt
func TestReleaseHandedOffMovesTheConversationToTheLane(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-1")
	reservedLocal(t, st, epoch, binding)
	owner, child := binding.Session, "local-child-1"
	fencedExec(t, st, `UPDATE sessions SET title = 'Trip plans', title_source = ? WHERE id = ?`, sessions.TitleUser, owner)
	if err := facet.ResetTarget(t.Context(), epoch, owner, bindingEntry(child)); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET session_key = 'tg:42', surface = 'telegram', chat_id = '42' WHERE id = ?`, child)
	if handed, err := facet.ReleaseHandedOff(t.Context(), epoch, []string{"discord"}); err != nil || len(handed) != 0 {
		t.Fatalf("ReleaseHandedOff of another lane = %v, %v", handed, err)
	}
	handed, err := facet.ReleaseHandedOff(t.Context(), epoch, []string{"telegram"})
	if err != nil || handed[owner] != (authority.HandedOff{Row: child, Source: "telegram"}) || len(handed) != 1 {
		t.Fatalf("ReleaseHandedOff = %v, %v", handed, err)
	}
	for query, want := range map[string]string{
		`SELECT session_key FROM sessions WHERE id = '` + owner + `'`: "tg:42",
		`SELECT surface FROM sessions WHERE id = '` + owner + `'`:     "telegram",
		`SELECT title FROM sessions WHERE id = '` + child + `'`:       "Trip plans",
	} {
		if got := fencedText(t, st, query); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`) + readCount(t, st, `SELECT COUNT(*) FROM session_receipt_segments`); n != 0 {
		t.Fatalf("the released receipt left %d rows", n)
	}
	_, err = facet.Receipt(t.Context(), owner)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt of a released conversation")
}
