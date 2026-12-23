package runner

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Skew is how early a run may legitimately serve its occurrence, for a clock that fires a little before the scheduled instant. A run
// that completed more than Skew before an occurrence cannot have served it.
const Skew = time.Minute

// Armed is an optional Fires extension for an external clock that names the occurrence it was armed for. A redelivered fire for a past
// occurrence that a run already completed, or is still running, is refused instead of running the job a second time.
type Armed interface {
	// ClaimAt claims job like Claim, refusing (nil without error) an occurrence at that a run already took. A zero at claims like Claim.
	// It returns an error when the ledger cannot be read, so the clock retries rather than risking a second run.
	ClaimAt(ctx context.Context, job string, at time.Time, force, manual bool) (*Claim, error)
}

// Completed returns the completed run attempt of origin from source that served the occurrence at, if the ledger holds one. A completion
// recorded more than Skew before the occurrence proves nothing and is ignored, and failed, cancelled, unknown and pruned attempts never
// prove an occurrence was served, so it stays eligible to run. It returns false when the ledger cannot be read.
func (r *Runner) Completed(cfg *config.Config, source, origin string, at time.Time) (Attempt, bool) {
	if at.IsZero() {
		return Attempt{}, false
	}
	db, ok, err := r.existing(cfg.Profile())
	if !ok || err != nil {
		return Attempt{}, false
	}
	found, err := readAttempts(context.Background(), db, "SELECT "+attemptColumns+` FROM attempts WHERE kind = ? AND source = ? AND origin = ?
		AND scheduled = ? AND status = ? AND (finished_at IS NULL OR finished_at >= ?) ORDER BY claimed_at DESC, id DESC LIMIT 1`, KindRun,
		source, origin, stamp(at), AttemptCompleted, stamp(at.Add(-Skew)))
	if err != nil || len(found) == 0 {
		return Attempt{}, false
	}
	return found[0], true
}

// Taken reports whether a run of origin from source already took the occurrence at: one completed it, or one is still claimed or running
// for it. A replay of the occurrence would run the job twice. It returns an error when the ledger cannot be read, because a caller must
// then refuse rather than risk a second run.
func (r *Runner) Taken(cfg *config.Config, source, origin string, at time.Time) (bool, error) {
	if at.IsZero() {
		return false, nil
	}
	db, ok, err := r.existing(cfg.Profile())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	var one int
	err = db.QueryRow(`SELECT 1 FROM attempts WHERE kind = ? AND source = ? AND origin = ? AND scheduled = ? AND status IN (?, ?) LIMIT 1`,
		KindRun, source, origin, stamp(at), AttemptClaimed, AttemptRunning).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	_, done := r.Completed(cfg, source, origin, at)
	return done, nil
}
