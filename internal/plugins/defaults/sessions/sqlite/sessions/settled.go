package sessions

import (
	"context"
	"database/sql"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The compaction of the results that settled inputs of live sessions keep. A settled input keeps its whole result, so the same input
// sent again inside the retry horizon gets the same answer byte for byte. Past the horizon an exact retry needs only the reply, the
// outcome flags and the usage, so a pass drops the copies of the transcript that a result carries, the way the retirement of a deleted
// session compacts the results of its inputs. A pass is bounded and costs one read when nothing is due, so the housekeeping of the store
// runs one on each of its ticks. The settlement time of an input and the mark that a pass visited it are columns of admissions:
// settled_at is set only on an input that settled with an outcome other than steering, so a queued, started or unknown input and an input
// passed to a running turn are never due

const (
	// settledRows caps the settled inputs that one compaction pass visits
	settledRows = 64
	// settledChars is the stored text, in characters, after which a pass that compacted a result stops, so one result always fits
	settledChars = 16 << 20
)

// CompactSettled compacts one bounded batch of the results that settled inputs keep past the retry horizon, oldest settlement first:
// the reply, the outcome flags and the usage stay, and the copies of the transcript go. It returns how many results it compacted. It
// reads first and writes only when an input is due, so a pass with nothing to do is one read and no write.
func (s *store) CompactSettled(ctx context.Context) (int, error) {
	return s.compactPass(ctx, now()-authority.RetryHorizon.Seconds(), settledRows, settledChars)
}

// compactPass runs one compaction pass over the inputs that settled at or before the time given, in seconds: a read that tells whether
// any input is due, and then one write only when one is. rows and chars bound the write as compactSettled says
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

// settledDue reports whether a compaction pass has an input to visit: one that settled at or before the time given, in seconds, and
// that no pass visited yet
func settledDue(ctx context.Context, q querier, before float64) (bool, error) {
	var due bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM admissions WHERE status = 'terminal' AND compacted = 0 AND settled_at <= ?
		AND outcome IS NOT ?)`, before, string(authority.OutcomeSteering)).Scan(&due)
	return due, err
}

// compactSettled compacts the results of the inputs that settled at or before the time given, in seconds, and that no pass visited yet,
// oldest settlement first and in admission order within one settlement time. It visits at most rows inputs, and it stops once chars
// characters of stored text are spent after its first compaction, the length of each result counted before its compaction. Every input
// it visits is marked visited, so no later pass reads it again. An input without a stored result, and one whose stored result does not
// decode, spends the budget of the pass, keeps what it stored and is not counted. It returns how many results it compacted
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

// compactStored returns the stored text of a result kept to what an exact retry reads once the transcript is no longer kept with it. The
// inner result object loses the copies of the transcript (the messages, which become an empty list, the last reasoning, the tool list and
// the user row the model saw), and every other key stays, so final_response still holds the reply that the stored text kept once. A
// result without an inner result object keeps every key, and a _stored value of the result's own stays escaped. The compaction of
// settled inputs of live sessions and the retirement of the inputs of a deleted session both write this text. A stored text that is not
// a JSON object is refused as storage_unavailable, and a value without a canonical form as invalid_params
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
