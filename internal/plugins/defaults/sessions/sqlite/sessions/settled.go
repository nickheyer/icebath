package sessions

import (
	"context"
	"database/sql"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Compacts settled admission results for live sessions. Within
// RetryHorizon, settled results stay verbatim for byte-identical retries.
// Past the horizon, transcript copies are stripped while retaining final_response,
// outcome flags, and usage. Each pass checks for due rows before opening a write.

const (
	// settledRows limits how many settled admissions are visited per compaction pass.
	settledRows = 64
	// settledChars limits stored result characters compacted per pass after the first compaction.
	settledChars = 16 << 20
)

// CompactSettled compacts one bounded batch of settled admission results older than RetryHorizon.
func (s *store) CompactSettled(ctx context.Context) (int, error) {
	return s.compactPass(ctx, now()-authority.RetryHorizon.Seconds(), settledRows, settledChars)
}

// compactPass checks whether any settled admissions are due up to before (Unix seconds) and compacts a bounded batch.
func (s *store) compactPass(ctx context.Context, before float64, rows int, chars int64) (int, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	due, err := settledDue(ctx, db, before)
	done()
	if err != nil || !due {
		return 0, err
	}
	compacted := 0
	err = s.write(ctx, func(tx *sql.Tx) error {
		var err error
		compacted, err = compactSettled(ctx, tx, before, rows, chars)
		return err
	})
	if err != nil {
		return 0, err
	}
	return compacted, nil
}

// settledDue reports whether any uncompacted terminal admission (excluding OutcomeSteering) settled at or before before.
func settledDue(ctx context.Context, q querier, before float64) (bool, error) {
	var due bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM admissions WHERE status = 'terminal' AND compacted = 0 AND settled_at <= ?
		AND outcome IS NOT ?)`, before, string(authority.OutcomeSteering)).Scan(&due)
	return due, err
}

// compactSettled compacts up to rows uncompacted terminal admissions settled at or before before,
// stopping once chars characters have been processed after the first compaction.
func compactSettled(ctx context.Context, tx *sql.Tx, before float64, rows int, chars int64) (int, error) {
	listed, err := tx.QueryContext(ctx, `SELECT admission_id FROM admissions WHERE status = 'terminal' AND compacted = 0 AND settled_at <= ?
		AND outcome IS NOT ? ORDER BY settled_at, seq LIMIT ?`, before, string(authority.OutcomeSteering), max(rows, 0))
	if err != nil {
		return 0, err
	}
	ids, err := collect(listed)
	if err != nil {
		return 0, err
	}
	visited, compacted := 0, 0
	var spent int64
	for _, id := range ids {
		if visited >= rows || compacted > 0 && spent >= chars {
			break
		}
		visited++
		var stored sql.NullString
		var size sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT result_json, length(result_json) FROM admissions WHERE admission_id = ?`, id).Scan(&stored,
			&size); err != nil {
			return 0, err
		}
		if stored.Valid {
			if kept, err := compactStored(stored.String); err == nil {
				if _, err := tx.ExecContext(ctx, `UPDATE admissions SET result_json = ?, compacted = 1 WHERE admission_id = ?`, kept, id); err != nil {
					return 0, err
				}
				compacted, spent = compacted+1, spent+size.Int64
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET compacted = 1 WHERE admission_id = ?`, id); err != nil {
			return 0, err
		}
	}
	return compacted, nil
}

// compactStored strips transcript copies (messages, last_reasoning, tools, _turn_user_row)
// from an admission result JSON object while preserving reply, flags, usage, and _stored escapes.
func compactStored(text string) (string, error) {
	result, err := loadResult(text)
	if err != nil {
		return "", err
	}
	if inner, ok := result.Value("result").(*jsonx.Object); ok {
		kept := jsonx.NewObject()
		for _, key := range inner.Keys() {
			if !slices.Contains([]string{"messages", "last_reasoning", "tools", "_turn_user_row"}, key) {
				kept.Set(key, inner.Value(key))
			}
		}
		kept.Set("messages", []any{})
		result.Set("result", kept)
	}
	stored, err := authority.CanonicalObject(encodeResult(result))
	if err != nil {
		return "", err
	}
	return authority.StoredText(stored), nil
}
