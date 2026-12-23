package sessions

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestSessionsContractEndOfAMissingIDCreatesNothing verifies End and Reopen return not-found without creating a session (upstream
// test_t7_t8_end_and_reopen_missing_are_silent_noops).
func TestSessionsContractEndOfAMissingIDCreatesNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	if err := st.End(ctx, "sessions-missing", sessions.EndNewSession); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("End(missing) = %v, want ErrNotFound", err)
	}
	lifecycleGone(t, st, "sessions-missing", "End(missing)")
	if err := st.Reopen(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Reopen(missing) = %v, want ErrNotFound", err)
	}
	lifecycleGone(t, st, "sessions-missing", "Reopen(missing)")
}

// TestSessionsContractReopenClearsEveryEndItTakesBack verifies Reopen clears every end reason so the session can end again (upstream
// test_t5_reopen_clears_end_fields).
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
			t.Fatalf("End(%s) = %q", reason, got)
		}
		if err := st.Reopen(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := lifecycleEnded(t, st, id); got != "-:0" {
			t.Fatalf("Reopen after End(%s) left %q", reason, got)
		}
		again := sessions.EndIdle
		if reason == again {
			again = sessions.EndNewSession
		}
		if err := st.End(ctx, id, again); err != nil {
			t.Fatal(err)
		}
		if got := lifecycleEnded(t, st, id); got != again+":1" {
			t.Fatalf("re-ending %s = %q, want %s:1", reason, got, again)
		}
	}
}

// TestSessionsContractTwoDiscardsRemoveTheSessionOnce verifies concurrent DiscardUnadmitted calls delete once without retiring the ID
// (upstream test_discard_two_discarders_exactly_one_true).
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
			t.Fatalf("round %d: concurrent DiscardUnadmitted = %v, want session removed once", round, removed)
		}
		lifecycleGone(t, st, id, "concurrent DiscardUnadmitted")
		if n := fencedText(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id); n != "0" {
			t.Fatalf("round %d: retirement marker count = %s, want 0", round, n)
		}
	}
}

// TestSessionsContractDeleteEmptyLeavesABusySession verifies delete_empty skips busy and open sessions while retiring idle empty ones
// (upstream test_delete_empty_skips_busy_rows_instead_of_refusing, test_count_and_delete_empty_sessions).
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
	var lines []string
	progress := func(line string, _ sessions.Tone) { lines = append(lines, line) }
	if err := st.deleteEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "Deleted 1 empty ended session") {
		t.Errorf("deleteEmpty output = %q, want 1 deleted session", lines)
	}
	lifecycleGone(t, st, "sessions-swept-idle", "deleteEmpty")
	for _, id := range []string{"sessions-swept-busy", "sessions-swept-open"} {
		if _, err := st.Get(ctx, id); err != nil {
			t.Errorf("%s error = %v, want retained", id, err)
		}
	}
	for id, want := range map[string]string{"sessions-swept-idle": "1", "sessions-swept-busy": "0"} {
		if n := fencedText(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = ?`, id); n != want {
			t.Errorf("%s retirement marker count = %s, want %s", id, n, want)
		}
	}
}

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
		t.Fatalf("ended state = %q, want %s:1", got, sessions.EndDisbanded)
	}
	if reason, reopened, err := st.ReopenClosed(ctx, "sessions-seat", "test", time.Second); err != nil || reopened || reason != "" {
		t.Fatalf("ReopenClosed(disbanded) = %q, %v, %v", reason, reopened, err)
	}
}
