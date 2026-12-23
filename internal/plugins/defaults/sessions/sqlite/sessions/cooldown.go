package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Compression cooldown tracks the deadline and error after a failed summary attempt, shared across processes.

func (s *store) RecordCooldown(ctx context.Context, id string, until time.Time, failure string) {
	if id == "" {
		return
	}
	// Keep any existing deadline when until is zero, updating only the error text.
	if until.IsZero() {
		s.writeCooldown(ctx, id, "store", `UPDATE sessions SET compression_failure_error = NULLIF(?, '') WHERE id = ?`, failure, id)
		return
	}
	// Preserve a later stored deadline so shorter waits cannot close the cooldown early; always update failure text.
	s.writeCooldown(ctx, id, "store", `UPDATE sessions SET compression_failure_cooldown_until = CASE WHEN compression_failure_cooldown_until IS NOT NULL
		AND compression_failure_cooldown_until > ?1 THEN compression_failure_cooldown_until ELSE ?1 END, compression_failure_error = NULLIF(?2, '')
		WHERE id = ?3`, seconds(until), failure, id)
}

func (s *store) ClearCooldown(ctx context.Context, id string) {
	if id == "" {
		return
	}
	s.writeCooldown(ctx, id, "clear", `UPDATE sessions SET compression_failure_cooldown_until = NULL, compression_failure_error = NULL WHERE id = ?`, id)
}

// writeCooldown updates the session's compression cooldown and notifies watchers on change, logging failures without returning them.
func (s *store) writeCooldown(ctx context.Context, id, action, statement string, args ...any) {
	changed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to " + action + " session compression cooldown")
		return
	}
	if changed {
		s.changed(id)
	}
}

func (s *store) ActiveCooldown(ctx context.Context, id string, at time.Time) (time.Time, string, error) {
	snapshot, err := s.CooldownSnapshot(ctx, id)
	if err != nil || snapshot.Until.IsZero() || !snapshot.Until.After(at) {
		return time.Time{}, "", err
	}
	return snapshot.Until, snapshot.Error, nil
}

func (s *store) CooldownSnapshot(ctx context.Context, id string) (sessions.CooldownSnapshot, error) {
	if id == "" {
		return sessions.CooldownSnapshot{}, nil
	}
	stored, err := s.readCooldownRetrying(ctx, id)
	if err != nil {
		return sessions.CooldownSnapshot{}, err
	}
	return stored.snapshot(), nil
}

// readCooldownRetrying reads the session's compression cooldown with transient I/O retries.
func (s *store) readCooldownRetrying(ctx context.Context, id string) (storedCooldown, error) {
	var stored storedCooldown
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		stored, err = readCooldown(ctx, db, id)
		return err
	})
	return stored, err
}

func (s *store) RestoreCooldown(ctx context.Context, id string, snapshot sessions.CooldownSnapshot) error {
	if err := snapshot.Check(); err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	if !snapshot.Present {
		current, err := s.CooldownSnapshot(ctx, id)
		if err != nil {
			return err
		}
		if current.Present {
			return fault.CooldownRestoreRefused(id, "Cannot restore compression cooldown for session "+id+": the session did not exist "+
				"previously and exists now.")
		}
		return nil
	}
	want := storedCooldown{exists: true}
	if !snapshot.Until.IsZero() {
		want.until = sql.NullFloat64{Float64: seconds(snapshot.Until), Valid: true}
	}
	if snapshot.Error != "" {
		want.failure = sql.NullString{String: snapshot.Error, Valid: true}
	}
	wrote := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET compression_failure_cooldown_until = ?, compression_failure_error = ? WHERE id = ?`,
			want.until, want.failure, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		wrote = n == 1
		return err
	})
	if err != nil {
		return err
	}
	// A deleted session has no cooldown state left to restore.
	if !wrote {
		log.Warn().Str("session", id).Msg("Session missing when restoring compression cooldown")
		return nil
	}
	s.changed(id)
	// Re-read after commit to detect concurrent modifications during a cancelled summary.
	actual, err := s.readCooldownRetrying(ctx, id)
	if err != nil {
		return err
	}
	if !actual.exists {
		log.Warn().Str("session", id).Msg("Session missing immediately after restoring compression cooldown")
		return nil
	}
	if actual != want {
		return fault.CooldownRestoreRefused(id, "Restored compression cooldown for session "+id+" to "+want.describe()+", but read back "+
			actual.describe()+"; the cancelled summary left it modified.")
	}
	return nil
}

// storedCooldown holds raw compression cooldown columns and whether the session exists.
type storedCooldown struct {
	exists  bool
	until   sql.NullFloat64
	failure sql.NullString
}

// readCooldown reads the session's stored cooldown columns without filtering by time.
func readCooldown(ctx context.Context, q querier, id string) (storedCooldown, error) {
	stored := storedCooldown{exists: true}
	err := q.QueryRowContext(ctx, `SELECT compression_failure_cooldown_until, compression_failure_error FROM sessions WHERE id = ?`, id).
		Scan(&stored.until, &stored.failure)
	if errors.Is(err, sql.ErrNoRows) {
		return storedCooldown{}, nil
	}
	return stored, err
}

// snapshot converts storedCooldown into a CooldownSnapshot.
func (c storedCooldown) snapshot() sessions.CooldownSnapshot {
	out := sessions.CooldownSnapshot{Present: c.exists, Error: c.failure.String}
	if c.until.Valid {
		out.Until = fromSeconds(c.until.Float64)
	}
	return out
}

// describe formats the stored cooldown deadline and failure text for error messages.
func (c storedCooldown) describe() string {
	parts := []string{"no deadline", "no failure"}
	if c.until.Valid {
		parts[0] = "deadline " + fromSeconds(c.until.Float64).UTC().Format(time.RFC3339Nano)
	}
	if c.failure.Valid {
		parts[1] = "failure " + strconv.Quote(c.failure.String)
	}
	return strings.Join(parts, " and ")
}
