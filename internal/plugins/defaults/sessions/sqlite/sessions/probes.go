package sessions

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The probes of sessions.Probes that ask one narrow question of the rows of a transcript: the newest dialogue text, where a row is stored
// and in what state, whether the turn of an input stored its user row, the rows around a row, and the newest result of a tool. The scans
// of the whole store and OneRead are in streams.go

// rowWait is how long LatestDialogue and StorageState wait for another process's lock, the wait upstream gives these two reads
const rowWait = time.Second

// resultPage is how many results of a tool LatestResult reads at a time, the newest first
const resultPage = 100

// supersededRow is true of the row under the alias m when it was rewound and its text survives nowhere else: a compaction stored a
// rewritten copy of its message (same uid, other text) that is active or folded. A rewound row whose message has no such copy, such as a
// row a rewind took back with every copy of it, is not superseded
const supersededRow = `(m.active = 0 AND m.compacted = 0 AND EXISTS (SELECT 1 FROM messages twin WHERE twin.session_id = m.session_id
	AND twin.message_uid = m.message_uid AND twin.id <> m.id AND (twin.active = 1 OR twin.compacted = 1) AND twin.content IS NOT m.content))`

// acceptedRows is the condition on a user row that the turn of an input appended and that no one marked seen yet
const acceptedRows = `session_id = ? AND admission = ? AND role = 'user' AND observed = 0`

// The text is the stored cell as it is. Spaces alone are no text, the way TRIM reads them
func (s *store) LatestDialogue(ctx context.Context, id string) (string, bool, error) {
	var text string
	found := false
	err := s.readWaiting(ctx, rowWait, func(q querier) error {
		err := q.QueryRowContext(ctx, `SELECT content FROM messages WHERE session_id = ? AND role IN ('user', 'assistant') AND active = 1
			AND content IS NOT NULL AND TRIM(content) <> '' ORDER BY id DESC LIMIT 1`, id).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			text, found = "", false
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil || !found {
		return "", false, err
	}
	return text, true, nil
}

// The row is found by its id alone, in whatever session it is stored. An active row is RowActive also while a compaction folded a copy of
// it, and a row that is neither active nor folded is RowRewound
func (s *store) StorageState(ctx context.Context, message int64) (sessions.StorageState, bool, error) {
	if message <= 0 {
		return sessions.StorageState{}, false, nil
	}
	var state sessions.StorageState
	found := false
	err := s.readWaiting(ctx, rowWait, func(q querier) error {
		var active, compacted bool
		err := q.QueryRowContext(ctx, `SELECT m.session_id, m.active, m.compacted, `+supersededRow+` FROM messages m WHERE m.id = ?`, message).Scan(
			&state.Session, &active, &compacted, &state.Superseded)
		if errors.Is(err, sql.ErrNoRows) {
			found = false
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		switch {
		case active:
			state.State = sessions.RowActive
		case compacted:
			state.State = sessions.RowArchived
		default:
			state.State = sessions.RowRewound
		}
		return nil
	})
	if err != nil || !found {
		return sessions.StorageState{}, false, err
	}
	return state, true, nil
}

// A rewound row never counts, so an input whose turn was taken back reads as not accepted
func (s *store) Accepted(ctx context.Context, id, admission string) (bool, error) {
	if id == "" || admission == "" {
		return false, nil
	}
	var held bool
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE `+acceptedRows+` AND (active = 1 OR compacted = 1))`, id,
			admission).Scan(&held)
	})
	return held, err
}

// A row a compaction folded is not the row a turn answers, so it reads as none
func (s *store) AcceptedRow(ctx context.Context, id, admission string) (int64, error) {
	if id == "" || admission == "" {
		return 0, nil
	}
	var row int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		err := db.QueryRowContext(ctx, `SELECT id FROM messages WHERE `+acceptedRows+` AND active = 1 ORDER BY id DESC LIMIT 1`, id,
			admission).Scan(&row)
		if errors.Is(err, sql.ErrNoRows) {
			row = 0
			return nil
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return row, nil
}

// The window holds the message itself and up to window rows before it and after it in id order, rows of every visibility, and Before and
// After count the rows on each side of the message. A negative window holds the message alone. Its statements read one view of the
// database, read again once when a write landed between them
func (s *store) Nearby(ctx context.Context, id string, message int64, window int) (sessions.Window, error) {
	var out sessions.Window
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = nearby(ctx, q, id, message, window)
			return err
		})
		if err != nil {
			return sessions.Window{}, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// nearby reads the window of Nearby through q
func nearby(ctx context.Context, q querier, id string, message int64, window int) (sessions.Window, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE id = ? AND session_id = ?`, message, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Window{}, nil
	}
	if err != nil {
		return sessions.Window{}, err
	}
	window = max(window, 0)
	// The rows before reach the message itself, which is why they are one more than the window and why Before counts one less
	before, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id <= ? ORDER BY id DESC LIMIT ?`, id, message,
		window+1)
	if err != nil {
		return sessions.Window{}, err
	}
	after, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id > ? ORDER BY id LIMIT ?`, id, message, window)
	if err != nil {
		return sessions.Window{}, err
	}
	reverse(before)
	return sessions.Window{Messages: append(before, after...), Before: max(0, len(before)-1), After: len(after)}, nil
}

// The lineage is the resume lineage of the session, read from the session back to its root, and each segment from its last place back to
// its first, a page at a time. A result is a row of the tool that a user can be shown, with a call id, at most longest characters long. It
// counts when the nearest earlier row of its segment that is no tool row, active or folded, is an assistant reply that calls the tool
// under the result's call id, and valid accepts its text; nil valid accepts any. A result is skipped when a row of the lineage with a
// greater id and the same uid was taken back, as the display read of the lineage hides that message. Places are slots, so the archived
// twin of a pruned result counts at the place of its message. Its statements read one view of the database, read again once when a write
// landed between them
func (s *store) LatestResult(ctx context.Context, id, tool string, longest int, valid func(text string) bool) (string, bool, error) {
	if id == "" || tool == "" {
		return "", false, nil
	}
	var text string
	var found bool
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			text, found, err = latestResult(ctx, q, id, tool, longest, valid)
			return err
		})
		if err != nil {
			return "", false, err
		}
		if held {
			break
		}
	}
	return text, found, nil
}

// storedResult is a result of a tool that LatestResult reads: its row, place, text, call id and uid
type storedResult struct {
	id, place       int64
	text, call, uid string
}

// latestResult reads the result of LatestResult through q
func latestResult(ctx context.Context, q querier, id, tool string, longest int, valid func(text string) bool) (string, bool, error) {
	lineage, err := resumeLineage(ctx, q, id)
	if err != nil || len(lineage) == 0 {
		return "", false, err
	}
	removed, err := removedResults(ctx, q, lineage, tool)
	if err != nil {
		return "", false, err
	}
	for _, segment := range slices.Backward(lineage) {
		place, row := int64(math.MaxInt64), int64(math.MaxInt64)
		for {
			page, err := resultsBefore(ctx, q, segment, tool, longest, place, row)
			if err != nil {
				return "", false, err
			}
			if len(page) == 0 {
				break
			}
			for _, result := range page {
				if result.call == "" || removed[result.uid] > result.id {
					continue
				}
				paired, err := pairedResult(ctx, q, segment, tool, result)
				if err != nil {
					return "", false, err
				}
				if paired && (valid == nil || valid(result.text)) {
					return result.text, true, nil
				}
			}
			last := page[len(page)-1]
			place, row = last.place, last.id
		}
	}
	return "", false, nil
}

// removedResults returns, for each uid of a result of the tool that a rewind took back in the lineage, the greatest id of such a row
func removedResults(ctx context.Context, q querier, lineage []string, tool string) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT message_uid, MAX(id) FROM messages WHERE session_id IN (`+marks(len(lineage))+`) AND active = 0
		AND compacted = 0 AND role = 'tool' AND tool_name = ? GROUP BY message_uid`, append(strings2any(lineage), tool)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	removed := map[string]int64{}
	for rows.Next() {
		var uid string
		var row int64
		if err := rows.Scan(&uid, &row); err != nil {
			return nil, err
		}
		removed[uid] = row
	}
	return removed, rows.Err()
}

// resultsBefore reads the next page of the results of the tool in the segment that a user can be shown, at most longest characters long,
// placed before the place and row given, the latest first
func resultsBefore(ctx context.Context, q querier, segment, tool string, longest int, place, row int64) ([]storedResult, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(display_slot, id), content, COALESCE(tool_call_id, ''), message_uid FROM messages
		WHERE session_id = ?1 AND role = 'tool' AND tool_name = ?2 AND `+displayable("messages")+` AND length(content) <= ?3
		AND (COALESCE(display_slot, id) < ?4 OR (COALESCE(display_slot, id) = ?4 AND id < ?5))
		ORDER BY COALESCE(display_slot, id) DESC, id DESC LIMIT ?6`, segment, tool, longest, place, row, resultPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []storedResult
	for rows.Next() {
		var result storedResult
		if err := rows.Scan(&result.id, &result.place, &result.text, &result.call, &result.uid); err != nil {
			return nil, err
		}
		page = append(page, result)
	}
	return page, rows.Err()
}

// pairedResult reports whether the nearest earlier row of the segment that is no tool row and is active or folded, by place and then id,
// is an assistant reply that calls the tool under the call id of the result. Ids are compared the way calls pair, by callID
func pairedResult(ctx context.Context, q querier, segment, tool string, result storedResult) (bool, error) {
	var roleText, calls string
	err := q.QueryRowContext(ctx, `SELECT role, COALESCE(tool_calls, '') FROM messages WHERE session_id = ?1 AND role IN ('assistant', 'user', 'system')
		AND (active = 1 OR compacted = 1) AND (COALESCE(display_slot, id) < ?2 OR (COALESCE(display_slot, id) = ?2 AND id < ?3))
		ORDER BY COALESCE(display_slot, id) DESC, id DESC LIMIT 1`, segment, result.place, result.id).Scan(&roleText, &calls)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || role(roleText) != sessionsv1.Role_ROLE_ASSISTANT {
		return false, err
	}
	want := callID(result.call)
	return slices.ContainsFunc(decodeCalls(calls), func(call *sessionsv1.ToolCall) bool {
		return call.GetName() == tool && callID(call.GetId()) == want
	}), nil
}

func (s *store) HasMessages(ctx context.Context) (bool, error) {
	var held bool
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		held = false
		var table bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'messages')`).Scan(
			&table); err != nil || !table {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages)`).Scan(&held)
	})
	return held, err
}
