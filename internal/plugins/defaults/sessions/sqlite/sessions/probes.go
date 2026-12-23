package sessions

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Narrow read probes for sessions.Probes: latest dialogue text, row storage state, input acceptance, nearby windows, and latest tool results.

// rowWait bounds how long LatestDialogue and StorageState wait on another process's lock.
const rowWait = time.Second

// resultPage is the page size used when scanning tool results backward in LatestResult.
const resultPage = 100

// supersededRow matches rewound rows that have an active or compacted twin with the same message_uid and different content.
const supersededRow = `(m.active = 0 AND m.compacted = 0 AND EXISTS (SELECT 1 FROM messages twin WHERE twin.session_id = m.session_id
	AND twin.message_uid = m.message_uid AND twin.id <> m.id AND (twin.active = 1 OR twin.compacted = 1) AND twin.content IS NOT m.content))`

// acceptedRows matches unseen user rows written for an admission.
const acceptedRows = `session_id = ? AND admission = ? AND role = 'user' AND observed = 0`

// LatestDialogue returns the exact stored content of the newest non-blank active user or assistant message.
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

// StorageState looks up a message row by ID and returns its session, lifecycle state, and whether it was superseded.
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

// Accepted reports whether an active or compacted user row exists for the admission and has not been observed.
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

// AcceptedRow returns the newest active user row ID for the admission, or 0 if none exists.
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

// Nearby returns the message and up to window surrounding rows on each side in ID order across a consistent snapshot.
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

// nearby reads the surrounding window using q.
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
	// Query window+1 rows ending at message so Before excludes the anchor row.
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

// LatestResult searches the resume lineage backward for the newest displayable, paired tool result within longest characters passing valid.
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

// storedResult represents a candidate tool result row scanned by LatestResult.
type storedResult struct {
	id, place       int64
	text, call, uid string
}

// latestResult scans the resume lineage through q for the newest valid tool result.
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

// removedResults returns the maximum rewound row ID per message_uid for tool in the lineage.
func removedResults(ctx context.Context, q querier, lineage []string, tool string) (map[string]int64, error) {
	removed := map[string]int64{}
	for _, batch := range chunks(lineage) {
		if err := func() error {
			rows, err := q.QueryContext(ctx, `SELECT message_uid, MAX(id) FROM messages WHERE session_id IN (`+marks(len(batch))+`) AND active = 0
				AND compacted = 0 AND role = 'tool' AND tool_name = ? GROUP BY message_uid`, append(strings2any(batch), tool)...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var uid string
				var row int64
				if err := rows.Scan(&uid, &row); err != nil {
					return err
				}
				if row > removed[uid] {
					removed[uid] = row
				}
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
	}
	return removed, nil
}

// resultsBefore reads a page of displayable tool results in segment preceding the given slot and row ID.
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

// pairedResult reports whether the nearest preceding non-tool message in segment is an assistant message calling tool with result's call ID.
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
