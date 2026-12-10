package mail

import (
	"context"
	"database/sql"
	"net/url"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a delivery that ended is kept, and how many that ended are kept of a profile past that
const (
	Kept     = 30 * 24 * time.Hour
	KeptMost = 2000
)

// Removes the deliveries that ended more than the time kept ago, and those of a profile past the newest it keeps, the pauses that are
// over, the exchanges of bots no message moved for that long and the ids of icebaths no longer told. How many deliveries went
func (s *Store) Prune(ctx context.Context) (int, error) {
	var removed int
	err := s.write(ctx, func(t *tx) error {
		removed = 0
		ended := `status IN (?, ?, ?, ?, ?)`
		args := []any{Settled, Failed, Cancelled, Refused, Ambiguous}
		n, err := affected(t.ExecContext(ctx, `DELETE FROM deliveries WHERE `+ended+` AND ended_at < ?`,
			append(args, t.now.Add(-Kept).UnixMilli())...))
		if err != nil {
			return err
		}
		removed += n
		n, err = affected(t.ExecContext(ctx, `DELETE FROM deliveries WHERE id IN (SELECT id FROM (SELECT id, ROW_NUMBER() OVER (
			PARTITION BY CASE WHEN target <> '' THEN target ELSE author END ORDER BY created_at DESC, rowid DESC) AS place FROM deliveries
			WHERE `+ended+`) WHERE place > ?)`, append(args, KeptMost)...))
		if err != nil {
			return err
		}
		removed += n
		if _, err := t.ExecContext(ctx, `DELETE FROM pauses WHERE until <= ?`, t.stamp()); err != nil {
			return err
		}
		if err := t.pruneChains(ctx); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM icebaths WHERE at < ?`, t.now.Add(-Kept).UnixMilli())
		return err
	})
	return removed, err
}

// Gives the new name of a renamed profile to its deliveries, to it and from it, to the pause of its loop guard, to the exchange its bot is
// in and to the ids its peers told. How many deliveries it had
func (s *Store) Rekey(ctx context.Context, old, renamed string) (int, error) {
	var moved int
	err := s.write(ctx, func(t *tx) error {
		to, err := affected(t.ExecContext(ctx, `UPDATE deliveries SET target = ?, lane = CASE WHEN lane = ? THEN ? ELSE lane END
			WHERE target = ?`, renamed, old, renamed, old))
		if err != nil {
			return err
		}
		from, err := affected(t.ExecContext(ctx, `UPDATE deliveries SET author = ? WHERE author = ? AND kind IN (?, ?, ?)`, renamed, old,
			FromBot, FromPerson, FromJob))
		if err != nil {
			return err
		}
		moved = to + from
		if _, err := t.ExecContext(ctx, `UPDATE OR REPLACE pauses SET target = ? WHERE target = ?`, renamed, old); err != nil {
			return err
		}
		if err := t.rekeyChains(ctx, old, renamed); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `UPDATE OR REPLACE icebaths SET profile = ? WHERE profile = ?`, renamed, old)
		return err
	})
	return moved, err
}

// Removes what is kept of a deleted profile: the deliveries to it and those it sent to the bots of its peers, the pause of its loop guard,
// the exchange its bot was in and the ids its peers told. What it sent to the bots of this icebath stays with them, with nothing to go back to. How many went
func (s *Store) Drop(ctx context.Context, profile string) (int, error) {
	var removed int
	err := s.write(ctx, func(t *tx) error {
		var err error
		removed, err = affected(t.ExecContext(ctx, `DELETE FROM deliveries WHERE target = ? OR (author = ? AND peer <> '' AND kind IN (?, ?))`,
			profile, profile, FromBot, FromPerson))
		if err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE deliveries SET reply_to = '' WHERE author = ? AND kind IN (?, ?, ?)`, profile, FromBot,
			FromPerson, FromJob); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM pauses WHERE target = ?`, profile); err != nil {
			return err
		}
		if err := t.dropChains(ctx, profile); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM icebaths WHERE profile = ?`, profile)
		return err
	})
	return removed, err
}

// How many deliveries the store keeps
func (s *Store) Count(ctx context.Context) (int64, error) {
	var n int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries`).Scan(&n)
	})
	return n, err
}

// Opens the file of the bots at the path to read, such as a copy a backup holds, without changing it
func readOnly(path string) (*sql.DB, error) {
	uri, err := sqlitex.URI(path, url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)"}}.Encode())
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", uri)
}

// Why the file at the path, the file of the bots or a copy of it, can't be used as one: another program's, or of a layout the bots can't
// bring into theirs. Empty when it can
func Inspect(ctx context.Context, path string) string {
	db, err := readOnly(path)
	if err != nil {
		return strs.Full(err.Error())
	}
	defer db.Close()
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return "It is not a valid database: " + strs.Full(err.Error())
	}
	if id != application {
		return "It is not icebath's bot message file."
	}
	want, err := sqlitex.Declare(ctx, schema)
	if err != nil {
		return strs.Full(err.Error())
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return "Its tables have another layout: " + strs.Full(err.Error())
	}
	return ""
}

// How many deliveries the file at the path holds, the file of the bots or a copy of it
func Tally(ctx context.Context, path string) (int64, error) {
	db, err := readOnly(path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var n int64
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries`).Scan(&n)
	return n, err
}

// How many rows the statement changed
func affected(result sql.Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}
