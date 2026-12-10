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

// listDigestSize is the length in bytes of the session list digest.
const listDigestSize = 16

// ListRevision reads state_meta list revision and SQLite schema_version in one transaction, waiting at most wait on contention.
// kept is false (and both numbers are 0) if state_meta or any of the three list triggers is missing, signaling callers to use ListDigest.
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
		// Match trigger parsing semantics so non-integer or unset metadata coerces to 0.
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

// ListDigest returns the present listFields columns and a 16-byte BLAKE2b digest over column metadata and every session's values ordered
// by id, read within one consistent transaction waiting at most wait on contention.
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

// listView executes fn inside a read transaction bounded by wait, retrying transient disk I/O errors via readRetrying.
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

// listColumns returns the subset of listFields present on the sessions table and whether the id column exists.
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

// listDigest hashes the field count, field names, and scanned column values across all sessions.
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

// listHash encodes typed SQLite values with unambiguous length-prefixed framing into an underlying hash.Hash.
type listHash struct {
	hash.Hash
	buf []byte
}

func (h *listHash) number(n int64) {
	h.write(binary.BigEndian.AppendUint64(append(h.buf[:0], 'i'), uint64(n)))
}

func (h *listHash) text(s string) {
	h.write(append(binary.AppendUvarint(append(h.buf[:0], 't'), uint64(len(s))), s...))
}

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
		return fmt.Errorf("unsupported column type %T in session list digest", v)
	}
	return nil
}

func (h *listHash) write(b []byte) {
	h.buf = b
	h.Hash.Write(b)
}
