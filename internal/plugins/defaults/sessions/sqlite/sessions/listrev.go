package sessions

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/blake2b"
)

// listDigestSize is the length in bytes of the digest of the session list
const listDigestSize = 16

// ListRevision returns the session list revision and the schema cookie of the file, both read in one view of the file whose wait for
// another process's lock lasts at most wait. The revision counts the writes that changed a column a session list shows, so an activity
// stamp never moves it. A copy restored over the file can carry the revision the file had over other rows, and SQLite moves the cookie
// of the file it restores into, so a list is current only while both are unchanged. kept is false, with zero for both numbers, when the
// file keeps no revision: it has no state_meta table, or one of the three triggers that move the revision is missing. A list then
// compares ListDigest. A lock held past wait fails with contention
func (s *store) ListRevision(ctx context.Context, wait time.Duration) (revision, cookie int64, kept bool, err error) {
	err = s.listView(ctx, wait, func(q querier) error {
		revision, cookie, kept = 0, 0, false
		var table int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'state_meta'`).Scan(&table)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// The stored value is read the way the triggers read it when they move it, so a value they would take as zero reads as zero
		var counted int64
		args := slices.Concat([]any{listRevisionKey}, strings2any(listTriggers), []any{len(listTriggers)})
		err = q.QueryRowContext(ctx, `SELECT CAST(COALESCE((SELECT value FROM state_meta WHERE key = ?), '0') AS INTEGER)
			WHERE (SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'sessions' AND name IN (`+
			marks(len(listTriggers))+`)) = ?`, args...).Scan(&counted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, `PRAGMA main.schema_version`).Scan(&cookie); err != nil {
			return err
		}
		revision, kept = counted, true
		return nil
	})
	if err != nil {
		return 0, 0, false, err
	}
	return revision, cookie, kept, nil
}

// ListDigest returns the listed columns that the sessions table has, in the order of listFields, and a 16 byte digest of the names of
// those columns and of their values in every session ordered by id, read in one view of the file whose wait for another process's lock
// lasts at most wait. A change to a listed column moves the digest and no other change does, so a list compares it when the file keeps
// no revision. Both are nil when the table has none of the listed columns, as a file without a sessions table has none. A lock held past
// wait fails with contention
func (s *store) ListDigest(ctx context.Context, wait time.Duration) (fields []string, digest []byte, err error) {
	err = s.listView(ctx, wait, func(q querier) error {
		fields, digest = nil, nil
		listed, ordered, err := listColumns(ctx, q)
		if err != nil || len(listed) == 0 {
			return err
		}
		sum, err := listDigest(ctx, q, listed, ordered)
		if err != nil {
			return err
		}
		fields, digest = listed, sum
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return fields, digest, nil
}

// listView runs fn inside one read transaction on one reader whose wait for another process's lock is at most wait, so every statement of
// fn sees the file as it was at one moment and none waits longer than the caller allows. The reader waits connBusy again once fn is done,
// whatever became of fn. A disk I/O error runs the view again, and every failure returns as the store's error for it, as readWaiting does
func (s *store) listView(ctx context.Context, wait time.Duration, fn func(q querier) error) error {
	return s.readRetrying(ctx, func(db *sql.DB) error {
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		return lockWait(ctx, conn, wait, func(querier) error {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			return fn(tx)
		})
	})
}

// listColumns returns the listed columns that the sessions table has, in the order of listFields, and whether it has the id column, by
// which the digest orders the sessions. A file without a sessions table has none of them
func listColumns(ctx context.Context, q querier) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info('sessions')`)
	if err != nil {
		return nil, false, err
	}
	names, err := collect(rows)
	if err != nil {
		return nil, false, err
	}
	var fields []string
	for _, field := range listFields {
		if slices.Contains(names, field) {
			fields = append(fields, field)
		}
	}
	return fields, slices.Contains(names, "id"), nil
}

// listDigest returns the digest of the count and names of the fields, and then of the values in those columns of every session, ordered by
// id when the table has that column
func listDigest(ctx context.Context, q querier, fields []string, ordered bool) ([]byte, error) {
	h, err := blake2b.New(listDigestSize, nil)
	if err != nil {
		return nil, err
	}
	sum := &listHash{Hash: h}
	sum.number(int64(len(fields)))
	for _, field := range fields {
		sum.text(field)
	}
	query := `SELECT ` + strings.Join(fields, ", ") + ` FROM sessions`
	if ordered {
		query += ` ORDER BY id`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]any, len(fields))
	targets := make([]any, len(fields))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		for _, value := range values {
			if err := sum.value(value); err != nil {
				return nil, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sum.Sum(nil), nil
}

// listHash is the digest of the session list as it is written. Each value goes in as a byte for its kind and then its content: eight bytes
// for a number, the length and then the bytes for a text or a blob, and nothing more for NULL. Two different runs of values therefore
// never write the same bytes
type listHash struct {
	hash.Hash
	// buf holds the bytes of the value written last, for the next value to reuse
	buf []byte
}

// number writes a whole number
func (h *listHash) number(n int64) {
	h.write(binary.BigEndian.AppendUint64(append(h.buf[:0], 'i'), uint64(n)))
}

// text writes a text
func (h *listHash) text(s string) {
	h.write(append(binary.AppendUvarint(append(h.buf[:0], 't'), uint64(len(s))), s...))
}

// value writes one value as the sessions table gives it: NULL, a whole number, a real number, a text or a blob, the five kinds SQLite
// stores. Any other kind fails
func (h *listHash) value(v any) error {
	switch v := v.(type) {
	case nil:
		h.write(append(h.buf[:0], 'n'))
	case int64:
		h.number(v)
	case float64:
		h.write(binary.BigEndian.AppendUint64(append(h.buf[:0], 'f'), math.Float64bits(v)))
	case string:
		h.text(v)
	case []byte:
		h.write(append(binary.AppendUvarint(append(h.buf[:0], 'b'), uint64(len(v))), v...))
	default:
		return fmt.Errorf("The session list digest can't read a value of the type %T.", v)
	}
	return nil
}

// write adds the bytes of one value to the digest and keeps them for the next value to reuse. Writing to a digest never fails
func (h *listHash) write(b []byte) {
	h.buf = b
	h.Hash.Write(b)
}
