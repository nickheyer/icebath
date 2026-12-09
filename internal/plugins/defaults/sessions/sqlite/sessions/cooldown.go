package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The compression wait of a session is the deadline before which no summary is tried after one failed, and the failure that set it. The
// verbs here write it whichever process runs the session, because a wait is no transcript row and the chat cleanup of a process that does
// not run the session holds compression off too

func (s *store) RecordCooldown(ctx context.Context, id string, until time.Time, failure string) {
	if id == "" {
		return
	}
	// A zero deadline is earlier than any stored one, so the stored deadline stays and only the failure text is written
	if until.IsZero() {
		s.writeCooldown(ctx, id, "stored", `UPDATE sessions SET compression_failure_error = NULLIF(?, '') WHERE id = ?`, failure, id)
		return
	}
	// The stored deadline stays when it is later than the one given, so a shorter wait written after a longer one never opens the window
	// early. The failure always takes the newest text
	s.writeCooldown(ctx, id, "stored", `UPDATE sessions SET compression_failure_cooldown_until = CASE WHEN compression_failure_cooldown_until IS NOT NULL
		AND compression_failure_cooldown_until > ?1 THEN compression_failure_cooldown_until ELSE ?1 END, compression_failure_error = NULLIF(?2, '')
		WHERE id = ?3`, seconds(until), failure, id)
}

func (s *store) ClearCooldown(ctx context.Context, id string) {
	if id == "" {
		return
	}
	s.writeCooldown(ctx, id, "cleared", `UPDATE sessions SET compression_failure_cooldown_until = NULL, compression_failure_error = NULL WHERE id = ?`, id)
}

// writeCooldown runs one statement on the compression wait of the session in its own write, and tells the watchers when the statement
// changed the session. A failure is logged and never returned, so the store never fails a summary that already failed. done names what
// the statement does to the wait, for the log
func (s *store) writeCooldown(ctx context.Context, id, done, statement string, args ...any) {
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
		log.Warn().Str("session", id).Err(err).Msg("The compression wait of the session could not be " + done)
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

// readCooldownRetrying reads the compression wait of the session on the store's readers, again after a disk I/O error of the passing state
// of the log, since the read changes nothing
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
			return fault.CooldownRestoreRefused(id, "The compression wait of session "+id+" could not be put back as it was, because the "+
				"session did not exist then and exists now.")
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
	// A session that is gone took its wait with it, so nothing is left to put back
	if !wrote {
		log.Warn().Str("session", id).Msg("The session was gone when its compression wait was put back")
		return nil
	}
	s.changed(id)
	// The wait is read again after the write committed, so a writer that changed it between the two is caught and the cancelled summary is
	// never reported as leaving the wait as it was
	actual, err := s.readCooldownRetrying(ctx, id)
	if err != nil {
		return err
	}
	if !actual.exists {
		log.Warn().Str("session", id).Msg("The session was gone right after its compression wait was put back")
		return nil
	}
	if actual != want {
		return fault.CooldownRestoreRefused(id, "The compression wait of session "+id+" was put back as "+want.describe()+", but it reads "+
			actual.describe()+", so the cancelled summary left it changed.")
	}
	return nil
}

// storedCooldown is the compression wait of a session as its columns store it, and whether the session exists
type storedCooldown struct {
	exists  bool
	until   sql.NullFloat64
	failure sql.NullString
}

// readCooldown reads the compression wait of the session without filtering by time. A session the store does not have reads as not existing
func readCooldown(ctx context.Context, q querier, id string) (storedCooldown, error) {
	stored := storedCooldown{exists: true}
	err := q.QueryRowContext(ctx, `SELECT compression_failure_cooldown_until, compression_failure_error FROM sessions WHERE id = ?`, id).
		Scan(&stored.until, &stored.failure)
	if errors.Is(err, sql.ErrNoRows) {
		return storedCooldown{}, nil
	}
	return stored, err
}

// snapshot returns the stored wait as a snapshot: no deadline reads as a zero time and no failure as an empty text
func (c storedCooldown) snapshot() sessions.CooldownSnapshot {
	out := sessions.CooldownSnapshot{Present: c.exists, Error: c.failure.String}
	if c.until.Valid {
		out.Until = fromSeconds(c.until.Float64)
	}
	return out
}

// describe tells the deadline and the failure of a stored wait in words, for a refusal
func (c storedCooldown) describe() string {
	parts := []string{"no deadline", "no failure"}
	if c.until.Valid {
		parts[0] = "the deadline " + fromSeconds(c.until.Float64).UTC().Format(time.RFC3339Nano)
	}
	if c.failure.Valid {
		parts[1] = "the failure " + strconv.Quote(c.failure.String)
	}
	return strings.Join(parts, " and ")
}
