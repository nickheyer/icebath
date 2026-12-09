package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

func (s *store) Note(ctx context.Context, id string, after int64, text string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, after_id, text, created_at) VALUES (?, ?, ?, ?)`, id, after, text,
			now())
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) KeepDelegation(ctx context.Context, kept sessions.KeptDelegation) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var found int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, kept.Session).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO session_delegations (delegation_id, session_id, started_by, completed_at, failed, record_json)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (delegation_id) DO UPDATE SET session_id = excluded.session_id, started_by = excluded.started_by,
			completed_at = excluded.completed_at, failed = excluded.failed, record_json = excluded.record_json`, kept.ID, kept.Session, kept.By,
			seconds(kept.Completed), boolInt(kept.Failed), string(kept.Record))
		return err
	})
}

func (s *store) KeptDelegations(ctx context.Context, filter sessions.DelegationFilter) ([][]byte, error) {
	if len(filter.Sessions) == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// A delegation stays under the session that started it, so a conversation's records are read from each of its sessions
	ids, err := lineage(ctx, db, filter.Sessions...)
	if err != nil {
		return nil, err
	}
	type kept struct {
		completed float64
		id        string
		record    []byte
	}
	var found []kept
	for _, chunk := range chunks(ids) {
		where, args := `session_id IN (`+marks(len(chunk))+`)`, strings2any(chunk)
		if filter.By != "" {
			where, args = where+` AND started_by = ?`, append(args, filter.By)
		}
		if filter.Failed {
			where += ` AND failed = 1`
		}
		rows, err := db.QueryContext(ctx, `SELECT completed_at, delegation_id, record_json FROM session_delegations WHERE `+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k kept
			var record string
			if err := rows.Scan(&k.completed, &k.id, &record); err != nil {
				rows.Close()
				return nil, err
			}
			k.record = []byte(record)
			found = append(found, k)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(found, func(x, y kept) int { return cmp.Or(cmp.Compare(x.completed, y.completed), strings.Compare(x.id, y.id)) })
	out := make([][]byte, len(found))
	for i, k := range found {
		out[i] = k.record
	}
	return out, nil
}

func (s *store) Notes(ctx context.Context, id string) ([]sessions.Note, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT after_id, text FROM session_notes WHERE session_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.Note
	for rows.Next() {
		var note sessions.Note
		if err := rows.Scan(&note.After, &note.Text); err != nil {
			return nil, err
		}
		out = append(out, note)
	}
	return out, rows.Err()
}
