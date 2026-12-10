package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Deadlines of the compression wait tests, each a whole second so it is stored and read back exactly
var (
	cooldownPast   = time.Unix(1_000_000_000, 0)
	cooldownNow    = time.Unix(2_000_000_000, 0)
	cooldownFuture = time.Unix(4_102_444_800, 0)
)

// cooldownSession opens a store with a session that this process does not run, since the compression wait verbs take no ownership guard
func cooldownSession(t *testing.T) (*store, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return st, created.GetId()
}

// cooldownOf returns the stored compression wait of the session, failing the test on a read error
func cooldownOf(t *testing.T, st *store, id string) sessions.CooldownSnapshot {
	t.Helper()
	snapshot, err := st.CooldownSnapshot(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// cooldownActive returns the compression wait running at the time, failing the test on a read error
func cooldownActive(t *testing.T, st *store, id string, at time.Time) (time.Time, string) {
	t.Helper()
	until, failure, err := st.ActiveCooldown(t.Context(), id, at)
	if err != nil {
		t.Fatal(err)
	}
	return until, failure
}

// A recorded wait reads back as running before its deadline, and its snapshot holds the deadline and the failure (upstream
// test_cooldown_record_and_active_read)
func TestCooldownRecordAndActiveRead(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownFuture, "provider timeout")
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.Equal(cooldownFuture) || failure != "provider timeout" {
		t.Errorf("the running wait reads %v %q", until, failure)
	}
	want := sessions.CooldownSnapshot{Present: true, Until: cooldownFuture, Error: "provider timeout"}
	if got := cooldownOf(t, st, id); !got.Until.Equal(want.Until) || got.Present != want.Present || got.Error != want.Error {
		t.Errorf("the snapshot reads %+v, want %+v", got, want)
	}
	if until, failure := cooldownActive(t, st, id, cooldownFuture); !until.IsZero() || failure != "" {
		t.Errorf("a wait reads as running at its own deadline: %v %q", until, failure)
	}
}

// A wait whose deadline passed reads as none running, and its snapshot keeps it (upstream test_cooldown_expired_reads_none_but_snapshot_survives)
func TestCooldownExpiredReadsNoneButSnapshotSurvives(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownPast, "old failure")
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("an expired wait reads as running: %v %q", until, failure)
	}
	if got := cooldownOf(t, st, id); !got.Present || !got.Until.Equal(cooldownPast) || got.Error != "old failure" {
		t.Errorf("the snapshot of an expired wait reads %+v", got)
	}
}

// The deadline keeps the later of the stored and the given one, the stored one compared as stored even when it passed, and the failure
// always takes the newest text (upstream test_cooldown_merge_max_keeps_longer_live_deadline_and_latest_error and
// test_quirk_expired_stored_deadline_still_wins_merge_max)
func TestCooldownKeepsTheLaterDeadlineAndTheNewestFailure(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	earlier, later := cooldownFuture.Add(-24*time.Hour), cooldownFuture.Add(24*time.Hour)
	st.RecordCooldown(ctx, id, cooldownFuture, "first")
	st.RecordCooldown(ctx, id, earlier, "second")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) || got.Error != "second" {
		t.Errorf("a shorter wait after a longer one reads %+v", got)
	}
	st.RecordCooldown(ctx, id, later, "third")
	if got := cooldownOf(t, st, id); !got.Until.Equal(later) || got.Error != "third" {
		t.Errorf("a longer wait reads %+v", got)
	}

	expired, id := cooldownSession(t)
	slightlyLater := cooldownPast.Add(5 * time.Second)
	expired.RecordCooldown(ctx, id, slightlyLater, "expired")
	expired.RecordCooldown(ctx, id, cooldownPast, "smaller expired")
	if got := cooldownOf(t, expired, id); !got.Until.Equal(slightlyLater) || got.Error != "smaller expired" {
		t.Errorf("an expired stored deadline lost to an earlier one: %+v", got)
	}
}

// A wait recorded without a deadline keeps the stored deadline, since no deadline is earlier than any, and still takes the failure text. An
// empty failure stores none
func TestCooldownWithoutADeadlineKeepsTheStoredOne(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	st.RecordCooldown(ctx, id, cooldownFuture, "first")
	st.RecordCooldown(ctx, id, time.Time{}, "second")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) || got.Error != "second" {
		t.Errorf("a wait without a deadline left %+v", got)
	}
	st.RecordCooldown(ctx, id, cooldownFuture, "")
	if got := cooldownOf(t, st, id); got.Error != "" {
		t.Errorf("an empty failure stored %q", got.Error)
	}
	fresh, other := cooldownSession(t)
	fresh.RecordCooldown(ctx, other, time.Time{}, "no deadline")
	if got := cooldownOf(t, fresh, other); !got.Until.IsZero() || got.Error != "no deadline" {
		t.Errorf("a wait without a deadline on a session without one reads %+v", got)
	}
}

// Clearing the wait empties both columns and keeps the session, so the snapshot is still present (upstream
// test_cooldown_clear_nulls_fields_but_record_stays_present)
func TestCooldownClearKeepsTheSession(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownFuture, "boom")
	st.ClearCooldown(t.Context(), id)
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("a cleared wait reads as running: %v %q", until, failure)
	}
	if got := cooldownOf(t, st, id); got != (sessions.CooldownSnapshot{Present: true}) {
		t.Errorf("a cleared wait reads %+v", got)
	}
}

// A snapshot put back reads as it was, also one whose deadline has a fraction of a second, which the store keeps as a number of seconds
// (upstream test_cooldown_restore_round_trips_exact_snapshot)
func TestCooldownRestoreRoundTrips(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	st.RecordCooldown(ctx, id, cooldownFuture, "original")
	snapshot := cooldownOf(t, st, id)
	st.ClearCooldown(ctx, id)
	if err := st.RestoreCooldown(ctx, id, snapshot); err != nil {
		t.Fatal(err)
	}
	if got := cooldownOf(t, st, id); !got.Until.Equal(snapshot.Until) || got.Present != snapshot.Present || got.Error != snapshot.Error {
		t.Errorf("the wait put back reads %+v, want %+v", got, snapshot)
	}

	fraction := cooldownFuture.Add(123456789 * time.Nanosecond)
	st.ClearCooldown(ctx, id)
	st.RecordCooldown(ctx, id, fraction, "fraction")
	snapshot = cooldownOf(t, st, id)
	st.ClearCooldown(ctx, id)
	if err := st.RestoreCooldown(ctx, id, snapshot); err != nil {
		t.Fatalf("a deadline with a fraction of a second was refused: %v", err)
	}
	if got := cooldownOf(t, st, id); got.Until.Sub(snapshot.Until).Abs() > time.Microsecond || got.Error != "fraction" {
		t.Errorf("the wait put back reads %+v, want %+v", got, snapshot)
	}

	if err := st.RestoreCooldown(ctx, id, sessions.CooldownSnapshot{Present: true}); err != nil {
		t.Fatal(err)
	}
	if got := cooldownOf(t, st, id); got != (sessions.CooldownSnapshot{Present: true}) {
		t.Errorf("an empty snapshot put back reads %+v", got)
	}
}

// A session the store does not have reads no wait and an absent snapshot, which clears and puts back to nothing. An absent snapshot put back
// over a session that exists refuses and changes nothing, a snapshot that is absent but carries a value refuses before any read, and a
// present snapshot over a session that is gone writes nothing (upstream test_cooldown_absent_record_reads_and_restore_edges)
func TestCooldownAbsentSessionEdges(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	ghost := "cooldown-ghost"
	if until, failure := cooldownActive(t, st, ghost, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("a missing session reads a running wait: %v %q", until, failure)
	}
	absent := cooldownOf(t, st, ghost)
	if absent != (sessions.CooldownSnapshot{}) {
		t.Errorf("a missing session reads %+v", absent)
	}
	st.ClearCooldown(ctx, ghost)
	st.RecordCooldown(ctx, ghost, cooldownFuture, "nobody")
	if err := st.RestoreCooldown(ctx, ghost, absent); err != nil {
		t.Fatal(err)
	}
	if err := st.RestoreCooldown(ctx, ghost, sessions.CooldownSnapshot{Present: true, Until: cooldownFuture, Error: "gone"}); err != nil {
		t.Fatalf("a snapshot over a session that is gone failed: %v", err)
	}
	if got := cooldownOf(t, st, ghost); got != absent {
		t.Errorf("a missing session reads %+v after the writes", got)
	}

	st.RecordCooldown(ctx, id, cooldownFuture, "live")
	err := st.RestoreCooldown(ctx, id, absent)
	if !errors.Is(err, fault.ErrCooldownRestoreRefused) || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("an absent snapshot over a session that exists gave %v", err)
	}
	if got := cooldownOf(t, st, id); !got.Present || !got.Until.Equal(cooldownFuture) || got.Error != "live" {
		t.Errorf("a refused restore left %+v", got)
	}
	var refusal *fault.Refusal
	if err := st.RestoreCooldown(ctx, id, sessions.CooldownSnapshot{Error: "carried"}); !errors.As(err, &refusal) {
		t.Errorf("an absent snapshot with a failure gave %v", err)
	}
	if got := cooldownOf(t, st, id); got.Error != "live" {
		t.Errorf("a refused snapshot changed the wait to %+v", got)
	}

	if until, failure, err := st.ActiveCooldown(ctx, "", cooldownNow); err != nil || !until.IsZero() || failure != "" {
		t.Errorf("an empty id reads %v %q (%v)", until, failure, err)
	}
	if err := st.RestoreCooldown(ctx, "", sessions.CooldownSnapshot{Present: true, Until: cooldownFuture}); err != nil {
		t.Errorf("an empty id failed the restore: %v", err)
	}
}

// A restore reads the wait again after it wrote it, and refuses when the wait it reads is not the one it wrote, so a cancelled summary is
// never reported as leaving the wait as it was
func TestCooldownRestoreVerifiesWhatItWrote(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER cooldown_meddler AFTER UPDATE OF compression_failure_cooldown_until ON sessions
			BEGIN UPDATE sessions SET compression_failure_error = 'changed meanwhile' WHERE id = new.id; END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := st.RestoreCooldown(ctx, id, sessions.CooldownSnapshot{Present: true, Until: cooldownFuture, Error: "original"})
	if !errors.Is(err, fault.ErrCooldownRestoreRefused) {
		t.Fatalf("a restore that reads another wait back gave %v", err)
	}
	if got := cooldownOf(t, st, id); got.Error != "changed meanwhile" {
		t.Errorf("the wait reads %+v", got)
	}
}

// The wait verbs write a session whichever process runs it, and the same write tells the watchers of the session
func TestCooldownWritesASessionThisProcessDoesNotRun(t *testing.T) {
	st, id := cooldownSession(t)
	changes, stop := st.Subscribe()
	defer stop()
	st.RecordCooldown(t.Context(), id, cooldownFuture, "held")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) {
		t.Fatalf("a session this process does not run reads %+v", got)
	}
	select {
	case ids := <-changes:
		if !slices.Equal(ids, []string{id}) {
			t.Errorf("the watchers heard of %v, want %s", ids, id)
		}
	default:
		t.Error("the watchers heard nothing of the wait")
	}
}
