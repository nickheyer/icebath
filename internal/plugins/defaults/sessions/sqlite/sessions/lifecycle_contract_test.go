package sessions

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// An end and a reopen of an id the store does not have write nothing and create no session: the store answers not found, the typed form of
// upstream's silent no-op (upstream test_t7_t8_end_and_reopen_missing_are_silent_noops)
func TestSessionsContractEndOfAMissingIDCreatesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	if err := st.End(ctx, "sessions-missing", sessions.EndNewSession); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("End of an id the store does not have gave %v, want not found", err)
	}
	lifecycleGone(t, st, "sessions-missing", "an end of an id the store does not have")
	if err := st.Reopen(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Reopen of an id the store does not have gave %v, want not found", err)
	}
	lifecycleGone(t, st, "sessions-missing", "a reopen of an id the store does not have")
}

// Reopen clears every end that End writes, whatever its reason, and the reopened session ends again with the reason it is given next
// (upstream test_t5_reopen_clears_end_fields, over the end reasons Icebath stamps)
func TestSessionsContractReopenClearsEveryEndItTakesBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, reason := range []string{sessions.EndNewSession, sessions.EndReset, sessions.EndSwitch, sessions.EndIdle, sessions.EndDaily,
		sessions.EndSuspended, sessions.EndResumeExpired, sessions.EndImported} {
		id := "sessions-reopened-" + reason
		lifecycleMade(t, st, id, "telegram", "sessions-chat-key")
		if err := st.End(ctx, id, reason); err != nil {
			t.Fatal(err)
		}
		if got := lifecycleEnded(t, st, id); got != reason+":1" {
			t.Fatalf("the end for %s left %q", reason, got)
		}
		if err := st.Reopen(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := lifecycleEnded(t, st, id); got != "-:0" {
			t.Fatalf("Reopen of a session that ended for %s left %q", reason, got)
		}
		again := sessions.EndIdle
		if reason == again {
			again = sessions.EndNewSession
		}
		if err := st.End(ctx, id, again); err != nil {
			t.Fatal(err)
		}
		if got := lifecycleEnded(t, st, id); got != again+":1" {
			t.Fatalf("the reopened session that ended for %s reads %q after its next end, want %s", reason, got, again)
		}
	}
}

// Two discards of one unadmitted session at once remove it once: one gives its id, the other nothing, and neither retires the id, in
// every round (upstream test_discard_two_discarders_exactly_one_true)
func TestSessionsContractTwoDiscardsRemoveTheSessionOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for round := range 5 {
		id := "sessions-discarded-" + string(rune('a'+round))
		lifecycleMade(t, st, id, "cli", "")
		removed := make([][]string, 2)
		failures := make([]error, 2)
		var both sync.WaitGroup
		for i := range removed {
			both.Go(func() { removed[i], failures[i] = st.DiscardUnadmitted(ctx, id) })
		}
		both.Wait()
		if err := errors.Join(failures...); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		lengths := []int{len(removed[0]), len(removed[1])}
		slices.Sort(lengths)
		if !slices.Equal(lengths, []int{0, 1}) || !slices.Contains(slices.Concat(removed...), id) {
			t.Fatalf("round %d: the two discards removed %v, want the session once", round, removed)
		}
		lifecycleGone(t, st, id, "a discard raced by another")
		if n := fencedText(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id); n != "0" {
			t.Fatalf("round %d: the discard left %s retirement markers, want none", round, n)
		}
	}
}

// The delete_empty task leaves an ended empty session that holds a queued input, and an open empty one, and deletes the idle ended session
// beside them with its id retired, so one busy session never stops the sweep (upstream test_delete_empty_skips_busy_rows_instead_of_refusing,
// test_count_and_delete_empty_sessions)
func TestSessionsContractDeleteEmptyLeavesABusySession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"sessions-swept-idle", "sessions-swept-busy", "sessions-swept-open"} {
		lifecycleMade(t, st, id, "cli", "")
	}
	for _, id := range []string{"sessions-swept-idle", "sessions-swept-busy"} {
		if err := st.End(ctx, id, sessions.EndNewSession); err != nil {
			t.Fatal(err)
		}
	}
	ledgerInsert(t, st, "sessions-swept-input", "sessions-swept-busy", "[]", "queued", "", 1, nil)
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, line) }
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err != nil {
		t.Fatal(err)
	}
	if len(said) != 1 || !strings.Contains(said[0], "Deleted 1 session that") {
		t.Errorf("the task says %q, want one session deleted", said)
	}
	lifecycleGone(t, st, "sessions-swept-idle", "the delete_empty task")
	for _, id := range []string{"sessions-swept-busy", "sessions-swept-open"} {
		if _, err := st.Get(ctx, id); err != nil {
			t.Errorf("%s reads %v after the task, want it kept", id, err)
		}
	}
	for id, want := range map[string]string{"sessions-swept-idle": "1", "sessions-swept-busy": "0"} {
		if n := fencedText(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id); n != want {
			t.Errorf("%s has %s retirement markers, want %s", id, n, want)
		}
	}
}

// A session whose room was disbanded ends with that reason as a boundary: End stamps it, a second end keeps it, and ReopenClosed leaves it
// as it leaves every boundary
func TestSessionsContractADisbandedRoomEndsItsSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	lifecycleMade(t, st, "sessions-seat", "rooms", "")
	if err := st.End(ctx, "sessions-seat", sessions.EndDisbanded); err != nil {
		t.Fatal(err)
	}
	if err := st.End(ctx, "sessions-seat", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	if got := lifecycleEnded(t, st, "sessions-seat"); got != sessions.EndDisbanded+":1" {
		t.Fatalf("the seat's session ended as %q, want %s", got, sessions.EndDisbanded)
	}
	if reason, reopened, err := st.ReopenClosed(ctx, "sessions-seat", "test", time.Second); err != nil || reopened || reason != "" {
		t.Fatalf("ReopenClosed of a disbanded room's session gave %q, %v, %v", reason, reopened, err)
	}
}
