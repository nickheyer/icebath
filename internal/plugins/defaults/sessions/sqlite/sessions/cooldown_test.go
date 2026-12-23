package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Whole-second test deadlines for exact round-trip comparison.
var (
	cooldownPast   = time.Unix(1_000_000_000, 0)
	cooldownNow    = time.Unix(2_000_000_000, 0)
	cooldownFuture = time.Unix(4_102_444_800, 0)
)

// cooldownSession opens a store with an unowned session.
func cooldownSession(t *testing.T) (*store, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return st, created.GetId()
}

// cooldownOf returns the session's stored compression cooldown snapshot.
func cooldownOf(t *testing.T, st *store, id string) sessions.CooldownSnapshot {
	t.Helper()
	snapshot, err := st.CooldownSnapshot(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// cooldownActive returns the active compression cooldown at the given time.
func cooldownActive(t *testing.T, st *store, id string, at time.Time) (time.Time, string) {
	t.Helper()
	until, failure, err := st.ActiveCooldown(t.Context(), id, at)
	if err != nil {
		t.Fatal(err)
	}
	return until, failure
}

// Verify RecordCooldown sets active cooldowns and CooldownSnapshot captures deadline and failure text.
func TestCooldownRecordAndActiveRead(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownFuture, "provider timeout")
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.Equal(cooldownFuture) || failure != "provider timeout" {
		t.Errorf("active cooldown = %v %q", until, failure)
	}
	want := sessions.CooldownSnapshot{Present: true, Until: cooldownFuture, Error: "provider timeout"}
	if got := cooldownOf(t, st, id); !got.Until.Equal(want.Until) || got.Present != want.Present || got.Error != want.Error {
		t.Errorf("snapshot = %+v, want %+v", got, want)
	}
	if until, failure := cooldownActive(t, st, id, cooldownFuture); !until.IsZero() || failure != "" {
		t.Errorf("cooldown active at deadline: %v %q", until, failure)
	}
}

// Verify expired cooldowns are inactive while their snapshot values remain intact.
func TestCooldownExpiredReadsNoneButSnapshotSurvives(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownPast, "old failure")
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("expired cooldown active: %v %q", until, failure)
	}
	if got := cooldownOf(t, st, id); !got.Present || !got.Until.Equal(cooldownPast) || got.Error != "old failure" {
		t.Errorf("expired snapshot = %+v", got)
	}
}

// Verify RecordCooldown keeps the later stored deadline and always updates the failure text.
func TestCooldownKeepsTheLaterDeadlineAndTheNewestFailure(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	earlier, later := cooldownFuture.Add(-24*time.Hour), cooldownFuture.Add(24*time.Hour)
	st.RecordCooldown(ctx, id, cooldownFuture, "first")
	st.RecordCooldown(ctx, id, earlier, "second")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) || got.Error != "second" {
		t.Errorf("shorter cooldown overwrote longer one: %+v", got)
	}
	st.RecordCooldown(ctx, id, later, "third")
	if got := cooldownOf(t, st, id); !got.Until.Equal(later) || got.Error != "third" {
		t.Errorf("longer cooldown = %+v", got)
	}

	expired, id := cooldownSession(t)
	slightlyLater := cooldownPast.Add(5 * time.Second)
	expired.RecordCooldown(ctx, id, slightlyLater, "expired")
	expired.RecordCooldown(ctx, id, cooldownPast, "smaller expired")
	if got := cooldownOf(t, expired, id); !got.Until.Equal(slightlyLater) || got.Error != "smaller expired" {
		t.Errorf("expired stored deadline overwritten by earlier one: %+v", got)
	}
}

// Verify zero deadlines preserve existing deadlines while updating failure text, and empty failures clear error text.
func TestCooldownWithoutADeadlineKeepsTheStoredOne(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	st.RecordCooldown(ctx, id, cooldownFuture, "first")
	st.RecordCooldown(ctx, id, time.Time{}, "second")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) || got.Error != "second" {
		t.Errorf("zero deadline modified state: %+v", got)
	}
	st.RecordCooldown(ctx, id, cooldownFuture, "")
	if got := cooldownOf(t, st, id); got.Error != "" {
		t.Errorf("empty failure stored %q", got.Error)
	}
	fresh, other := cooldownSession(t)
	fresh.RecordCooldown(ctx, other, time.Time{}, "no deadline")
	if got := cooldownOf(t, fresh, other); !got.Until.IsZero() || got.Error != "no deadline" {
		t.Errorf("zero deadline without prior cooldown = %+v", got)
	}
}

// Verify ClearCooldown clears both cooldown columns while keeping the session present.
func TestCooldownClearKeepsTheSession(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	st.RecordCooldown(t.Context(), id, cooldownFuture, "boom")
	st.ClearCooldown(t.Context(), id)
	if until, failure := cooldownActive(t, st, id, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("cleared cooldown active: %v %q", until, failure)
	}
	if got := cooldownOf(t, st, id); got != (sessions.CooldownSnapshot{Present: true}) {
		t.Errorf("cleared snapshot = %+v", got)
	}
}

// Verify RestoreCooldown round-trips whole-second, sub-second, and empty snapshots.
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
		t.Errorf("restored snapshot = %+v, want %+v", got, snapshot)
	}

	fraction := cooldownFuture.Add(123456789 * time.Nanosecond)
	st.ClearCooldown(ctx, id)
	st.RecordCooldown(ctx, id, fraction, "fraction")
	snapshot = cooldownOf(t, st, id)
	st.ClearCooldown(ctx, id)
	if err := st.RestoreCooldown(ctx, id, snapshot); err != nil {
		t.Fatalf("sub-second deadline refused: %v", err)
	}
	if got := cooldownOf(t, st, id); got.Until.Sub(snapshot.Until).Abs() > time.Microsecond || got.Error != "fraction" {
		t.Errorf("restored snapshot = %+v, want %+v", got, snapshot)
	}

	if err := st.RestoreCooldown(ctx, id, sessions.CooldownSnapshot{Present: true}); err != nil {
		t.Fatal(err)
	}
	if got := cooldownOf(t, st, id); got != (sessions.CooldownSnapshot{Present: true}) {
		t.Errorf("restored empty snapshot = %+v", got)
	}
}

// Verify missing session handling and conflict detection in RestoreCooldown.
func TestCooldownAbsentSessionEdges(t *testing.T) {
	t.Parallel()
	st, id := cooldownSession(t)
	ctx := t.Context()
	ghost := "cooldown-ghost"
	if until, failure := cooldownActive(t, st, ghost, cooldownNow); !until.IsZero() || failure != "" {
		t.Errorf("missing session has active cooldown: %v %q", until, failure)
	}
	absent := cooldownOf(t, st, ghost)
	if absent != (sessions.CooldownSnapshot{}) {
		t.Errorf("missing session snapshot = %+v", absent)
	}
	st.ClearCooldown(ctx, ghost)
	st.RecordCooldown(ctx, ghost, cooldownFuture, "nobody")
	if err := st.RestoreCooldown(ctx, ghost, absent); err != nil {
		t.Fatal(err)
	}
	if err := st.RestoreCooldown(ctx, ghost, sessions.CooldownSnapshot{Present: true, Until: cooldownFuture, Error: "gone"}); err != nil {
		t.Fatalf("restoring present snapshot over missing session failed: %v", err)
	}
	if got := cooldownOf(t, st, ghost); got != absent {
		t.Errorf("missing session snapshot = %+v after writes", got)
	}

	st.RecordCooldown(ctx, id, cooldownFuture, "live")
	err := st.RestoreCooldown(ctx, id, absent)
	if !errors.Is(err, fault.ErrCooldownRestoreRefused) || !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("absent snapshot over existing session = %v", err)
	}
	if got := cooldownOf(t, st, id); !got.Present || !got.Until.Equal(cooldownFuture) || got.Error != "live" {
		t.Errorf("refused restore modified snapshot to %+v", got)
	}
	var refusal *fault.Refusal
	if err := st.RestoreCooldown(ctx, id, sessions.CooldownSnapshot{Error: "carried"}); !errors.As(err, &refusal) {
		t.Errorf("absent snapshot with error = %v", err)
	}
	if got := cooldownOf(t, st, id); got.Error != "live" {
		t.Errorf("refused snapshot modified cooldown to %+v", got)
	}

	if until, failure, err := st.ActiveCooldown(ctx, "", cooldownNow); err != nil || !until.IsZero() || failure != "" {
		t.Errorf("empty id ActiveCooldown = %v %q (%v)", until, failure, err)
	}
	if err := st.RestoreCooldown(ctx, "", sessions.CooldownSnapshot{Present: true, Until: cooldownFuture}); err != nil {
		t.Errorf("empty id RestoreCooldown failed: %v", err)
	}
}

// Verify RestoreCooldown re-reads after commit and refuses when concurrent writes alter the stored state.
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
		t.Fatalf("concurrently modified restore = %v", err)
	}
	if got := cooldownOf(t, st, id); got.Error != "changed meanwhile" {
		t.Errorf("cooldown = %+v", got)
	}
}

// Verify cooldown writes work on unowned sessions and notify subscribers.
func TestCooldownWritesASessionThisProcessDoesNotRun(t *testing.T) {
	st, id := cooldownSession(t)
	changes, stop := st.Subscribe()
	defer stop()
	st.RecordCooldown(t.Context(), id, cooldownFuture, "held")
	if got := cooldownOf(t, st, id); !got.Until.Equal(cooldownFuture) {
		t.Fatalf("unowned session cooldown = %+v", got)
	}
	select {
	case ids := <-changes:
		if !slices.Equal(ids, []string{id}) {
			t.Errorf("subscribers received %v, want %s", ids, id)
		}
	default:
		t.Error("expected subscriber notification")
	}
}
