package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a run of a reply this icebath answers for a room elsewhere is told, past its end
const GuestKept = 30 * 24 * time.Hour

// A seat a profile of this computer holds in a room another icebath hosts, as the grant of it reserved it
type Guest struct {
	Room, Member, Profile string
	// Icebath the room was made on, and the one that hosts it now at its epoch
	Home, Authority string
	Epoch           int64
	// When the reservation runs out, and when it was revoked, zero while it was not
	Expires, Revoked time.Time
}

// Refusal of a seat that is not well formed
func (g Guest) check() error {
	for _, field := range [][2]string{{g.Room, "id of a room"}, {g.Member, "id of a member"}, {g.Profile, "profile of a member"},
		{g.Home, "icebath a room was made on"}, {g.Authority, "icebath that hosts a room"}} {
		if err := exact(field[0], field[1]); err != nil {
			return err
		}
	}
	if g.Epoch < 1 {
		return refuse(causeInvalid, "A seat names the epoch its room is hosted at, from 1.")
	}
	return nil
}

// Reserves the seat for the room as hosted at its epoch until the time given: a newer epoch takes the seat from an older one, which is
// revoked with every other seat of the room for the profile at an older epoch, and the same epoch is the seat again. ErrReauthorize
// when a newer epoch, or the same epoch hosted elsewhere, holds the seat
func (s *Store) Reserve(ctx context.Context, guest Guest) error {
	if err := guest.check(); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		now := t.stamp()
		if guest.Expires.UnixMilli() <= now {
			return refuse(causeInvalid, "A seat is reserved until a time to come.")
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
			if epoch > guest.Epoch || epoch == guest.Epoch && authority != guest.Authority {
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
		_, err = t.ExecContext(ctx, `INSERT INTO guests (room_id, member_id, profile, home, authority, epoch, expires_at, revoked_at, `+
			`created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?) ON CONFLICT (room_id, member_id, profile) DO UPDATE SET `+
			`home = excluded.home, authority = excluded.authority, epoch = excluded.epoch, expires_at = MAX(guests.expires_at, `+
			`excluded.expires_at), revoked_at = NULL, updated_at = excluded.updated_at`, guest.Room, guest.Member, guest.Profile, guest.Home,
			guest.Authority, guest.Epoch, guest.Expires.UnixMilli(), now, now)
		return err
	})
}

// The seats profiles of this computer hold now in rooms of other icebaths, not run out and not revoked, by room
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

// Whether the seat is held now as the grant names it: reserved for that host at that epoch, not run out and not revoked
func (s *Store) Holds(ctx context.Context, guest Guest) (bool, error) {
	var held bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM guests WHERE room_id = ? AND member_id = ? AND profile = ? AND `+
			`authority = ? AND epoch = ? AND expires_at > ? AND revoked_at IS NULL)`, guest.Room, guest.Member, guest.Profile,
			guest.Authority, guest.Epoch, time.Now().UnixMilli()).Scan(&held)
	})
	return held, err
}

// Revokes every grant of the scope issued up to now, and the seat it reserved, for as long as the grant could have been used
func (s *Store) Revoke(ctx context.Context, scope string, guest Guest, until time.Time) error {
	if err := guest.check(); err != nil {
		return err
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

// Hands back every seat the profile holds in rooms of other icebaths, as the profile goes or takes another name, saying how many it held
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

// Whether a grant of the scope issued at the time was revoked since
func (s *Store) Revoked(ctx context.Context, scope string, issued time.Time) (bool, error) {
	var revoked bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM revoked WHERE scope = ? AND expires_at > ? AND before_at >= ?)`, scope,
			time.Now().UnixMilli(), issued.UnixMilli()).Scan(&revoked)
	})
	return revoked, err
}

// A reply of a member of a room elsewhere that a profile of this computer answers here, as a run of that profile
type GuestRun struct {
	// Seat it is of, the task and the try of the room's own it is
	Scope, Task string
	Generation  int64
	// Run of the runner host that answers it, and what that run was started as
	Run, Origin string
	// Profile that answers, the room, the member and the epoch the room was hosted at
	Profile, Room, Member string
	Epoch                 int64
	// Digest of what the room asked, which a second admission of the same try must match
	Digest string
	// queued, running, waiting_for_approval, stopping, completed, failed or cancelled
	Status string
	// Session of the profile it answers in, empty before one is made
	Session string
	// What it answered once it ended, the files it shared and why it failed, with the kind of failure of the provider and why the host
	// stopped it where either did
	Output, Error, Cause, Halt string
	Files                      []GuestFile
	// Approvals it waits on
	Approvals                 []GuestAsk
	Created, Updated, Expires time.Time
}

// An approval a reply run here for a room elsewhere waits on
type GuestAsk struct {
	ID       string    `json:"id"`
	Command  string    `json:"command,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Title    string    `json:"title,omitempty"`
	Choices  []string  `json:"choices"`
	Deadline time.Time `json:"deadline,omitzero"`
}

// States of a run of a reply here for a room elsewhere, as the room that asked is told them
const (
	GuestQueued    = "queued"
	GuestRunning   = "running"
	GuestWaiting   = "waiting_for_approval"
	GuestStopping  = "stopping"
	GuestCompleted = "completed"
	GuestFailed    = "failed"
	GuestCancelled = "cancelled"
)

// Whether a run of a reply here for a room elsewhere is over
func GuestOver(status string) bool {
	return status == GuestCompleted || status == GuestFailed || status == GuestCancelled
}

const guestRunColumns = "scope, task_id, generation, run_id, origin, profile, room_id, member_id, epoch, digest, status, session, " +
	"output, error, cause, halt, files, approvals, created_at, updated_at, expires_at"

// The run a row holds
func scanGuestRun(row scanner) (GuestRun, error) {
	var run GuestRun
	var files, asks string
	var created, updated, expires int64
	if err := row.Scan(&run.Scope, &run.Task, &run.Generation, &run.Run, &run.Origin, &run.Profile, &run.Room, &run.Member, &run.Epoch,
		&run.Digest, &run.Status, &run.Session, &run.Output, &run.Error, &run.Cause, &run.Halt, &files, &asks, &created, &updated,
		&expires); err != nil {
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

// Takes in the run of a try of a reply for the seat: the run taken before for the try when its digest is the same, and true;
// ErrTaskTaken when the try was taken with something else
func (s *Store) AdmitGuest(ctx context.Context, run GuestRun) (GuestRun, bool, error) {
	for _, field := range [][2]string{{run.Task, "id of a task"}, {run.Run, "id of a run"}, {run.Profile, "profile of a member"},
		{run.Room, "id of a room"}, {run.Member, "id of a member"}} {
		if err := exact(field[0], field[1]); err != nil {
			return GuestRun{}, false, err
		}
	}
	if run.Generation < 1 || run.Epoch < 1 || run.Scope == "" || run.Digest == "" || run.Origin == "" {
		return GuestRun{}, false, refuse(causeInvalid, "A run of a reply for a room elsewhere names its seat, its try and what it answers.")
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
			return refuse(causeTaskTaken, "That try of the reply was taken already with something else.")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		now := t.stamp()
		if _, err := t.ExecContext(ctx, `INSERT INTO guest_runs (`+guestRunColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', `+
			`'', '', '[]', '[]', ?, ?, ?)`, run.Scope, run.Task, run.Generation, run.Run, run.Origin, run.Profile, run.Room, run.Member,
			run.Epoch, run.Digest, GuestQueued, run.Session, now, now, now+GuestKept.Milliseconds()); err != nil {
			return err
		}
		kept, err = scanGuestRun(t.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE run_id = ?`, run.Run))
		return err
	})
	return kept, replayed, err
}

// The run of the id of the seat; ErrNoTask when the seat has none of that id
func (s *Store) GuestRun(ctx context.Context, scope, run string) (GuestRun, error) {
	var found GuestRun
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = scanGuestRun(q.QueryRowContext(ctx, `SELECT `+guestRunColumns+` FROM guest_runs WHERE scope = ? AND run_id = ?`, scope,
			run))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoTask, "There is no run %s of that seat.", run)
		}
		return err
	})
	return found, err
}

// Keeps how the run stands: its status, what it answered, its files and the approvals it waits on. A run that ended stays as it ended
func (s *Store) TellGuest(ctx context.Context, run GuestRun) error {
	files, err := json.Marshal(nonNil(run.Files))
	if err != nil {
		return err
	}
	asks, err := json.Marshal(nonNil(run.Approvals))
	if err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE guest_runs SET status = ?, session = CASE WHEN ? = '' THEN session ELSE ? END, output = ?, `+
			`error = ?, cause = ?, halt = ?, files = ?, approvals = ?, updated_at = ? WHERE run_id = ? AND status NOT IN ('completed', `+
			`'failed', 'cancelled')`, run.Status, run.Session, run.Session, run.Output, strs.Clip(run.Error, 4096), run.Cause, run.Halt,
			string(files), string(asks), t.stamp(), run.Run)
		return err
	})
}

// The run of the try of the task of the seat, false when the try was never taken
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

// Takes back the run of a reply that never started, so the same try asked again is taken afresh
func (s *Store) DropGuest(ctx context.Context, run string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM guest_runs WHERE run_id = ? AND status = ?`, run, GuestQueued)
		return err
	})
}

// Session the profile answered the member of the room in last, from the newest of its runs here that has one; empty for none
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

// A slice as JSON writes an empty list, never null
func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// Runs of replies the profile answers for the room that have not ended, the oldest first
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

// Removes the runs of replies for rooms elsewhere past the time they are told, the seats past their time and the revocations no grant
// could outlive; how many runs went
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
