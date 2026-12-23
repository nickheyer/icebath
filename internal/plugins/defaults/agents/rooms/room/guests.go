package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// GuestKept is how long completed guest runs remain stored for lookup.
const GuestKept = 30 * 24 * time.Hour

// Guest represents a remote room seat reservation held by a local profile.
type Guest struct {
	Room, Member, Profile string
	// Home is the room's originating instance; Authority is the current host instance at Epoch.
	Home, Authority string
	Epoch           int64
	// Expires is reservation expiration; Revoked is revocation timestamp (zero if active).
	Expires, Revoked time.Time
}

// check validates required Guest reservation fields.
func (g Guest) check() error {
	for _, field := range [][2]string{{g.Room, "room id"}, {g.Member, "member id"}, {g.Profile, "member profile"},
		{g.Home, "icebath a room was made on"}, {g.Authority, "host icebath"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if g.Epoch < 1 {
		return refuse(causeInvalid, "Seat reservation requires a 1-based host epoch.")
	}
	return nil
}

// outranked reports whether (authority, epoch) supersedes g's reservation.
func (g Guest) outranked(authority string, epoch int64) bool {
	return epoch > g.Epoch || epoch == g.Epoch && authority != g.Authority
}

// checkScope validates that scope is a 64-character lowercase hex SHA-256 digest.
func checkScope(scope string) error {
	if len(scope) != 64 || strings.Trim(scope, "0123456789abcdef") != "" {
		return refuse(causeInvalid, "Seat scope must be a 64-character lowercase hex SHA-256 digest.")
	}
	return nil
}

// Reserve records or renews a guest seat reservation, revoking older-epoch reservations for the profile
// and rejecting claims outranked by newer epochs or conflicting authorities.
func (s *Store) Reserve(ctx context.Context, guest Guest) error {
	if err := guest.check(); err != nil {
		return err
	}
	// Reject already-expired reservations before acquiring the database write lock.
	if guest.Expires.UnixMilli() <= time.Now().UnixMilli() {
		return refuse(causeInvalid, "Reservation expiration must be in the future.")
	}
	return s.write(ctx, func(t *tx) error {
		now := t.stamp()
		if guest.Expires.UnixMilli() <= now {
			return refuse(causeInvalid, "Reservation expiration must be in the future.")
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM guests WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		rows, err := t.QueryContext(ctx, `SELECT authority, epoch FROM guests WHERE room_id = ? AND profile = ? AND revoked_at IS NULL`,
			guest.Room, guest.Profile)
		if err != nil {
			return err
		}
		for rows.Next() {
			var authority string
			var epoch int64
			if err := rows.Scan(&authority, &epoch); err != nil {
				rows.Close()
				return err
			}
			if guest.outranked(authority, epoch) {
				rows.Close()
				return ErrReauthorize
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE guests SET revoked_at = ?, updated_at = ? WHERE room_id = ? AND profile = ? AND epoch < ? `+
			`AND revoked_at IS NULL`, now, now, guest.Room, guest.Profile, guest.Epoch); err != nil {
			return err
		}
		// Reject stale claims for the member's own seat even if the newer reservation was already revoked.
		var authority string
		var epoch int64
		err = t.QueryRowContext(ctx, `SELECT authority, epoch FROM guests WHERE room_id = ? AND member_id = ? AND profile = ?`, guest.Room,
			guest.Member, guest.Profile).Scan(&authority, &epoch)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case guest.outranked(authority, epoch):
			return ErrReauthorize
		}
		_, err = t.ExecContext(ctx, `INSERT INTO guests (room_id, member_id, profile, home, authority, epoch, expires_at, revoked_at, `+
			`created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?) ON CONFLICT (room_id, member_id, profile) DO UPDATE SET `+
			`home = excluded.home, authority = excluded.authority, epoch = excluded.epoch, expires_at = MAX(guests.expires_at, `+
			`excluded.expires_at), revoked_at = NULL, updated_at = excluded.updated_at`, guest.Room, guest.Member, guest.Profile, guest.Home,
			guest.Authority, guest.Epoch, guest.Expires.UnixMilli(), now, now)
		return err
	})
}

// Guests lists all active, non-expired local guest reservations ordered by room and member ID.
func (s *Store) Guests(ctx context.Context) ([]Guest, error) {
	var out []Guest
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT room_id, member_id, profile, home, authority, epoch, expires_at FROM guests WHERE `+
			`expires_at > ? AND revoked_at IS NULL ORDER BY room_id, member_id`, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var guest Guest
			var expires int64
			if err := rows.Scan(&guest.Room, &guest.Member, &guest.Profile, &guest.Home, &guest.Authority, &guest.Epoch, &expires); err != nil {
				return err
			}
			guest.Expires = time.UnixMilli(expires)
			out = append(out, guest)
		}
		return rows.Err()
	})
	return out, err
}

// Holds reports whether guest has an active, unrevoked, unexpired reservation for its exact authority and epoch.
func (s *Store) Holds(ctx context.Context, guest Guest) (bool, error) {
	var held bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM guests WHERE room_id = ? AND member_id = ? AND profile = ? AND `+
			`authority = ? AND epoch = ? AND expires_at > ? AND revoked_at IS NULL)`, guest.Room, guest.Member, guest.Profile,
			guest.Authority, guest.Epoch, time.Now().UnixMilli()).Scan(&held)
	})
	return held, err
}

// Revoke revokes grants for scope issued before now until until, marking the matching guest seat revoked.
func (s *Store) Revoke(ctx context.Context, scope string, guest Guest, until time.Time) error {
	if err := checkScope(scope); err != nil {
		return err
	}
	if err := guest.check(); err != nil {
		return err
	}
	// Skip database write when revocation expiration is already in the past.
	if until.UnixMilli() <= time.Now().UnixMilli() {
		return nil
	}
	return s.write(ctx, func(t *tx) error {
		now := t.stamp()
		if until.UnixMilli() <= now {
			return nil
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM revoked WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO revoked (scope, before_at, expires_at) VALUES (?, ?, ?) ON CONFLICT (scope) DO UPDATE `+
			`SET before_at = MAX(revoked.before_at, excluded.before_at), expires_at = MAX(revoked.expires_at, excluded.expires_at)`, scope, now,
			until.UnixMilli()); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE guests SET revoked_at = ?, updated_at = ? WHERE room_id = ? AND member_id = ? AND profile = ? `+
			`AND authority = ? AND epoch = ?`, now, now, guest.Room, guest.Member, guest.Profile, guest.Authority, guest.Epoch)
		return err
	})
}

// Unseat revokes all active remote seat reservations held by profile and returns the count updated.
func (s *Store) Unseat(ctx context.Context, profile string) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		changed, err := t.ExecContext(ctx, `UPDATE guests SET revoked_at = ?, updated_at = ? WHERE profile = ? AND revoked_at IS NULL AND `+
			`expires_at > ?`, t.stamp(), t.stamp(), profile, t.stamp())
		if err != nil {
			return err
		}
		n, err := changed.RowsAffected()
		gone = int(n)
		return err
	})
	return gone, err
}

// Revoked reports whether grants for scope issued at or before issued are currently revoked.
func (s *Store) Revoked(ctx context.Context, scope string, issued time.Time) (bool, error) {
	if err := checkScope(scope); err != nil {
		return false, err
	}
	var revoked bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM revoked WHERE scope = ? AND expires_at > ? AND before_at >= ?)`, scope,
			time.Now().UnixMilli(), issued.UnixMilli()).Scan(&revoked)
	})
	return revoked, err
}

// GuestRun represents a local execution run handling a reply task for a remote room member.
type GuestRun struct {
	// Scope, Task, and Generation identify the seat scope and remote task attempt.
	Scope, Task string
	Generation  int64
	// Run and Origin identify the local runner execution.
	Run, Origin string
	// Profile, Room, Member, and Epoch identify the answering local profile and remote room seat.
	Profile, Room, Member string
	Epoch                 int64
	// Digest is the task request hash verified on duplicate admission retries.
	Digest string
	// Status is one of GuestQueued, GuestRunning, GuestWaiting, GuestStopping, GuestCompleted, GuestFailed, or GuestCancelled.
	Status string
	// Session is the profile session ID handling this run (empty until assigned).
	Session string
	// Output, Error, Cause, Halt, Files, and Approvals store execution outputs, failures, and pending prompts.
	Output, Error, Cause, Halt string
	Files                      []GuestFile
	Approvals                  []GuestAsk
	Created, Updated, Expires  time.Time
	// Tools lists the first tool calls of a completed run, and Omitted counts the calls past them.
	Tools   []ToolUse
	Omitted int
	// Tool and Progressed report the tool a live run is in now and its latest step; only the running process knows them.
	Tool       string
	Progressed time.Time
}

// GuestAsk represents a pending approval prompt requested during a GuestRun.
type GuestAsk struct {
	ID       string    `json:"id"`
	Command  string    `json:"command,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Title    string    `json:"title,omitempty"`
	Choices  []string  `json:"choices"`
	Deadline time.Time `json:"deadline,omitzero"`
}

// Status constants for remote guest runs.
const (
	GuestQueued    = "queued"
	GuestRunning   = "running"
	GuestWaiting   = "waiting_for_approval"
	GuestStopping  = "stopping"
	GuestCompleted = "completed"
	GuestFailed    = "failed"
	GuestCancelled = "cancelled"
)

// GuestOver reports whether status is a terminal guest run state.
func GuestOver(status string) bool {
	return status == GuestCompleted || status == GuestFailed || status == GuestCancelled
}

const guestRunColumns = "scope, task_id, generation, run_id, origin, profile, room_id, member_id, epoch, digest, status, session, " +
	"output, error, cause, halt, files, approvals, created_at, updated_at, expires_at, tools, omitted"

// scanGuestRun scans one GuestRun row matching guestRunColumns.
func scanGuestRun(row scanner) (GuestRun, error) {
	var run GuestRun
	var files, asks, tools string
	var created, updated, expires int64
	if err := row.Scan(&run.Scope, &run.Task, &run.Generation, &run.Run, &run.Origin, &run.Profile, &run.Room, &run.Member, &run.Epoch,
		&run.Digest, &run.Status, &run.Session, &run.Output, &run.Error, &run.Cause, &run.Halt, &files, &asks, &created, &updated,
		&expires, &tools, &run.Omitted); err != nil {
		return GuestRun{}, err
	}
	if err := json.Unmarshal([]byte(tools), &run.Tools); err != nil {
		return GuestRun{}, err
	}
	if err := json.Unmarshal([]byte(files), &run.Files); err != nil {
		return GuestRun{}, err
	}
	if err := json.Unmarshal([]byte(asks), &run.Approvals); err != nil {
		return GuestRun{}, err
	}
	run.Created, run.Updated, run.Expires = time.UnixMilli(created), time.UnixMilli(updated), time.UnixMilli(expires)
	return run, nil
}

// AdmitGuest enqueues a guest execution run for a remote task attempt, replaying idempotently when Digest matches.
func (s *Store) AdmitGuest(ctx context.Context, run GuestRun) (GuestRun, bool, error) {
	for _, field := range [][2]string{{run.Task, "task id"}, {run.Run, "run id"}, {run.Profile, "member profile"},
		{run.Room, "room id"}, {run.Member, "member id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return GuestRun{}, false, err
		}
	}
	if run.Generation < 1 || run.Epoch < 1 || run.Scope == "" || run.Digest == "" || run.Origin == "" {
		return GuestRun{}, false, refuse(causeInvalid, "Guest run requires a seat scope, generation, epoch, digest, and origin.")
	}
	var kept GuestRun
	var replayed bool
	err := s.write(ctx, func(t *tx) error {
		existing, err := scanGuestRun(t.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE scope = ? AND task_id = ? `+
			`AND generation = ?`, run.Scope, run.Task, run.Generation))
		switch {
		case err == nil && existing.Digest == run.Digest:
			kept, replayed = existing, true
			return nil
		case err == nil:
			return refuse(causeTaskTaken, "That task attempt already has a different guest run.")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		now := t.stamp()
		if _, err := t.ExecContext(ctx, `INSERT INTO guest_runs (`+guestRunColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', `+
			`'', '', '[]', '[]', ?, ?, ?, '[]', 0)`, run.Scope, run.Task, run.Generation, run.Run, run.Origin, run.Profile, run.Room, run.Member,
			run.Epoch, run.Digest, GuestQueued, run.Session, now, now, now+GuestKept.Milliseconds()); err != nil {
			return err
		}
		kept, err = scanGuestRun(t.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE run_id = ?`, run.Run))
		return err
	})
	return kept, replayed, err
}

// GuestRun returns the GuestRun for scope and run ID, or ErrNoTask if missing.
func (s *Store) GuestRun(ctx context.Context, scope, run string) (GuestRun, error) {
	var found GuestRun
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = scanGuestRun(q.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE scope = ? AND run_id = ?`, scope,
			run))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoTask, "No guest run %s exists for that seat.", run)
		}
		return err
	})
	return found, err
}

// TellGuest updates status, session, output, errors, files, and approvals for a non-terminal GuestRun.
func (s *Store) TellGuest(ctx context.Context, run GuestRun) error {
	files, err := json.Marshal(nonNil(run.Files))
	if err != nil {
		return err
	}
	asks, err := json.Marshal(nonNil(run.Approvals))
	if err != nil {
		return err
	}
	if len(run.Tools) > MaxToolRecords {
		run.Omitted += len(run.Tools) - MaxToolRecords
		run.Tools = run.Tools[:MaxToolRecords]
	}
	tools, err := json.Marshal(nonNil(run.Tools))
	if err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE guest_runs SET status = ?, session = CASE WHEN ? = '' THEN session ELSE ? END, output = ?, `+
			`error = ?, cause = ?, halt = ?, files = ?, approvals = ?, tools = ?, omitted = ?, updated_at = ? WHERE run_id = ? AND status `+
			`NOT IN ('completed', 'failed', 'cancelled')`, run.Status, run.Session, run.Session, run.Output, strs.Clip(run.Error, 4096),
			run.Cause, run.Halt, string(files), string(asks), string(tools), max(run.Omitted, 0), t.stamp(), run.Run)
		return err
	})
}

// GuestTry returns the GuestRun for (scope, task, generation), or false if none exists.
func (s *Store) GuestTry(ctx context.Context, scope, task string, generation int64) (GuestRun, bool, error) {
	var found GuestRun
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = scanGuestRun(q.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE scope = ? AND task_id = ? AND `+
			`generation = ?`, scope, task, generation))
		if errors.Is(err, sql.ErrNoRows) {
			found, ok = GuestRun{}, false
			return nil
		}
		ok = err == nil
		return err
	})
	return found, ok, err
}

// DropGuest deletes a still-queued GuestRun that never started so it can be re-admitted cleanly.
func (s *Store) DropGuest(ctx context.Context, run string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM guest_runs WHERE run_id = ? AND status = ?`, run, GuestQueued)
		return err
	})
}

// GuestSession returns the most recent session ID used by profile for member in room, or "".
func (s *Store) GuestSession(ctx context.Context, room, member, profile string) (string, error) {
	var session string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		err := q.QueryRowContext(ctx, `SELECT session FROM guest_runs WHERE room_id = ? AND member_id = ? AND profile = ? AND session != '' `+
			`ORDER BY created_at DESC LIMIT 1`, room, member, profile).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return session, err
}

// nonNil replaces nil slices with empty slices so JSON marshals as [] instead of null.
func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// GuestRuns returns all unfinished guest runs for profile in room, oldest first.
func (s *Store) GuestRuns(ctx context.Context, room, profile string) ([]GuestRun, error) {
	var out []GuestRun
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE room_id = ? AND profile = ? AND status NOT IN `+
			`('completed', 'failed', 'cancelled') ORDER BY created_at, run_id`, room, profile)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanGuestRun(rows)
			if err != nil {
				return err
			}
			out = append(out, run)
		}
		return rows.Err()
	})
	return out, err
}

// PruneGuests removes finished remote-room reply runs past their expiry, expired seats and expired revocations, and returns the removed
// run count
func (s *Store) PruneGuests(ctx context.Context) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		now := t.stamp()
		result, err := t.ExecContext(ctx, `DELETE FROM guest_runs WHERE expires_at <= ? AND status IN ('completed', 'failed', 'cancelled')`,
			now)
		if err != nil {
			return err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		gone = int(removed)
		if _, err := t.ExecContext(ctx, `DELETE FROM guests WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM revoked WHERE expires_at <= ?`, now)
		return err
	})
	return gone, err
}
