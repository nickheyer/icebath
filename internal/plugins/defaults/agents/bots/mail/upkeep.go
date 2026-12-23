package mail

import (
	"context"
	"database/sql"
	"net/url"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retention limits for completed deliveries.
const (
	Kept     = 30 * 24 * time.Hour
	KeptMost = 2000
)

// Prune deletes expired deliveries, excess history per profile, expired pauses, stale chains, emptied fan-out groups, and old peer IDs.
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
		if _, err := t.ExecContext(ctx, `DELETE FROM fans WHERE created_at < ? AND id NOT IN (SELECT fan FROM deliveries WHERE fan <> '')`,
			t.now.Add(-time.Hour).UnixMilli()); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM icebaths WHERE at < ?`, t.now.Add(-Kept).UnixMilli())
		return err
	})
	return removed, err
}

// Rekey updates delivery, pause, chain, peer, and removed-bot records after a profile rename, returning the number of updated
// deliveries.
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
		if _, err := t.ExecContext(ctx, `UPDATE fans SET bot = ? WHERE bot = ?`, renamed, old); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE OR REPLACE unlisted SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `UPDATE OR REPLACE icebaths SET profile = ? WHERE profile = ?`, renamed, old)
		return err
	})
	return moved, err
}

// Drop deletes incoming deliveries, peer deliveries, pauses, chains, peer IDs, and the removed-bot record for a deleted profile.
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
		if _, err := t.ExecContext(ctx, `DELETE FROM fans WHERE bot = ?`, profile); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM unlisted WHERE profile = ?`, profile); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM icebaths WHERE profile = ?`, profile)
		return err
	})
	return removed, err
}

// Count returns the total number of deliveries in the store.
func (s *Store) Count(ctx context.Context) (int64, error) {
	var n int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deliveries`).Scan(&n)
	})
	return n, err
}

// readOnly opens a bots database path in read-only mode.
func readOnly(path string) (*sql.DB, error) {
	uri, err := sqlitex.URI(path, url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)"}}.Encode())
	if err != nil {
		return nil, err
	}
	return sql.Open("sqlite", uri)
}

// Inspect checks whether path is a valid, schema-compatible bots database, returning an error description if not.
func Inspect(ctx context.Context, path string) string {
	db, err := readOnly(path)
	if err != nil {
		return strs.Full(err.Error())
	}
	defer db.Close()
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return "Not a valid database: " + strs.Full(err.Error())
	}
	if id != application {
		return "Not an icebath bot message database."
	}
	want, err := sqlitex.Declare(ctx, schema)
	if err != nil {
		return strs.Full(err.Error())
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		return "Incompatible table layout: " + strs.Full(err.Error())
	}
	return ""
}

// Tally returns the delivery count in a read-only bots database file.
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

// affected returns the number of rows modified by a SQL statement.
func affected(result sql.Result, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}
