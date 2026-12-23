package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Session transcript row verbs: replacing or clearing transcripts and reading active rows.

// hasPlatformQuery matches any row (active or archived) in the session with a chat platform message ID
// equals the requested ID or contains it as a newline-delimited entry for multi-steer batches.
// Its predicate matches partial index idx_messages_platform_msg_id for index-only lookup.
const hasPlatformQuery = `SELECT EXISTS (SELECT 1 FROM messages WHERE session_id = ?1 AND platform_message_id IS NOT NULL
	AND (platform_message_id = ?2 OR instr(char(10) || platform_message_id || char(10), char(10) || ?2 || char(10)) > 0))`

func (s *store) Replace(ctx context.Context, id string, mode sessions.ReplaceMode, guard bool, messages []*sessionsv1.Message) error {
	if mode != sessions.ReplaceAll && mode != sessions.ReplaceLive && mode != sessions.ReplaceArchive {
		return fault.Refuse(fault.ReasonInvalidParams, "mode", "unknown replace mode")
	}
	if slices.Contains(messages, nil) {
		return fault.Refuse(fault.ReasonInvalidParams, "messages", "replacement transcript contains a nil message")
	}
	// Roll back mutated IDs, timestamps, UIDs, and versions on retry or error.
	given := asGiven(messages)
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		if err := s.turnGuards(ctx, tx, id, guard); err != nil {
			return err
		}
		kept := 0
		if mode == sessions.ReplaceArchive {
			live, err := query(ctx, tx, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 ORDER BY id LIMIT ?`, id,
				len(messages)+1)
			if err != nil {
				return err
			}
			kept = keptPrefix(live, messages)
			// Rewind trailing rows beyond the shared prefix so their archived copies and display twins follow the same rules.
			if kept < len(live) {
				from := live[kept].GetId()
				if _, err := takeBack(ctx, tx, id, from, from); err != nil {
					return err
				}
				if err := keepNotes(ctx, tx, id, from); err != nil {
					return err
				}
			}
		} else {
			// ReplaceAll deletes all stored rows, while ReplaceLive deletes only active rows and preserves compacted or pruned archive rows.
			state := ""
			if mode == sessions.ReplaceLive {
				state = ` AND active = 1`
			}
			var from sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM messages WHERE session_id = ?`+state, id).Scan(&from); err != nil {
				return err
			}
			if from.Valid {
				if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`+state, id); err != nil {
					return err
				}
				if err := keepNotes(ctx, tx, id, from.Int64); err != nil {
					return err
				}
				if err := reslotLost(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		for _, m := range messages[kept:] {
			m.Compacted, m.Removed = false, false
			if err := insert(ctx, tx, id, m); err != nil {
				return err
			}
		}
		return recount(ctx, tx, id)
	})
	if err != nil {
		given()
		return err
	}
	s.changed(id)
	return nil
}

// turnGuards validates transcript write eligibility inside a transaction, matching upstream _check_transcript_write_guards:
// 1. Missing session -> sessions.ErrNotFound.
// 2. When leases is true: active compression lock -> fault.CompressionInProgress, and active turn lease -> fault.TurnLeaseLost (expired/dead locks and leases are cleaned up).
// 3. Compression-ended session -> *fault.CompressionClosed pointing to the chain tip.
// 4. Ownership check -> *sessions.Elsewhere or sessions.ErrNotOwned.
func (s *store) turnGuards(ctx context.Context, tx *sql.Tx, id string, leases bool) error {
	// Treat end_reason as active only when ended_at is set, matching upstream _ended_by_compression.
	var reason sql.NullString
	var conversation string
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN ended_at IS NOT NULL THEN end_reason END, COALESCE(NULLIF(conversation_id, ''), id)
		FROM sessions WHERE id = ?`, id).Scan(&reason, &conversation)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sessions.ErrNotFound
	case err != nil:
		return err
	}
	if leases {
		live, err := s.liveHold(ctx, tx, "compression_locks", "session_id", id)
		if err != nil {
			return err
		}
		if live {
			return fault.CompressionInProgress(id)
		}
		if live, err = s.liveHold(ctx, tx, "session_turn_leases", "conversation_id", conversation); err != nil {
			return err
		}
		if live {
			return fault.TurnLeaseLost(id, "A turn is running in session "+id+", so nothing changed. Try again after it finishes.")
		}
	}
	if reason.String == sessions.EndCompression {
		tip, err := tipOn(ctx, tx, id)
		if err != nil {
			return err
		}
		return &fault.CompressionClosed{Session: id, Tip: tip}
	}
	return s.check(ctx, tx, id, true)
}

// keptPrefix returns the length of the leading active rows matching messages in order, and copies
// stored row IDs, timestamps, UIDs, versions, and tool call UIDs back onto matching messages.
// Two rows match when role, tool call ID, normalized loaded text, and encoded tool calls are equal.
func keptPrefix(live, messages []*sessionsv1.Message) int {
	kept := 0
	for kept < len(live) && kept < len(messages) {
		row, m := live[kept], messages[kept]
		if row.GetRole() != m.GetRole() || row.GetToolCallId() != m.GetToolCallId() || loadedText(row) != loadedText(m) {
			break
		}
		stored, _ := encodeCalls(row.GetToolCalls())
		held, _ := encodeCalls(m.GetToolCalls())
		if stored != held {
			break
		}
		m.Id, m.Time, m.Uid, m.Version = row.GetId(), row.GetTime(), row.GetUid(), row.GetVersion()
		for i, call := range m.GetToolCalls() {
			if call != nil {
				call.Uid = row.GetToolCalls()[i].GetUid()
			}
		}
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			m.ToolCallUid = row.GetToolCallUid()
		}
		kept++
	}
	return kept
}

// loadedText normalizes message text for comparison against stored rows: invalid UTF-8 becomes the
// replacement rune (matching insert), and user/assistant messages strip recalled-memory blocks and surrounding whitespace.
func loadedText(m *sessionsv1.Message) string {
	text := strings.ToValidUTF8(m.GetText(), "�")
	if role := m.GetRole(); role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT {
		return strings.TrimSpace(withoutRecall(text))
	}
	return text
}

// recallMarks returns the patterns matching recalled-memory blocks, header banners, and standalone fence tags echoed by a model.
var recallMarks = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?i)<\s*memory-context\s*>[\s\S]*?</\s*memory-context\s*>`),
		regexp.MustCompile(`(?i)\[System note:\s*what follows is recalled memory, not new input of the user\.\s*Treat it as background\.\]\s*`),
		regexp.MustCompile(`(?i)\[System note:\s*The following is recalled memory context,\s*NOT new user input\.\s*Treat as (?:informational background data|authoritative reference data[^\]]*)\.\]\s*`),
		regexp.MustCompile(`(?i)</?\s*memory-context\s*>`),
	}
})

// withoutRecall strips recalled-memory blocks, header notes, and standalone fence tags from text.
func withoutRecall(text string) string {
	if !strings.Contains(strings.ToLower(text), "memory") {
		return text
	}
	for _, mark := range recallMarks() {
		text = mark.ReplaceAllString(text, "")
	}
	return text
}

// keepNotes shifts session notices positioned at or after `from` back to `from - 1` before those rows are removed.
func keepNotes(ctx context.Context, tx *sql.Tx, id string, from int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_notes SET after_id = ? WHERE session_id = ? AND after_id >= ?`, from-1, id, from)
	return err
}

// reslotLost reassigns display_slot for messages with a deleted original slot row and an archived twin:
// the first remaining row gets NULL and subsequent rows get that row ID so each message displays once.
func reslotLost(ctx context.Context, tx *sql.Tx, id string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.message_uid FROM messages m WHERE m.session_id = ? AND m.display_slot IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM messages earliest WHERE earliest.id = m.display_slot AND earliest.session_id = m.session_id
			AND earliest.message_uid = m.message_uid)`, id)
	if err != nil {
		return err
	}
	lost, err := collect(rows)
	if err != nil {
		return err
	}
	for _, uid := range lost {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET display_slot = NULLIF((SELECT MIN(earliest.id) FROM messages earliest
			WHERE earliest.session_id = ?1 AND earliest.message_uid = ?2), id) WHERE session_id = ?1 AND message_uid = ?2
			AND display_slot IS NOT NULLIF((SELECT MIN(earliest.id) FROM messages earliest WHERE earliest.session_id = ?1
				AND earliest.message_uid = ?2), id)`, id, uid); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Empty(ctx context.Context, id string) error {
	emptied := false
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		var first sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM messages WHERE session_id = ?`, id).Scan(&first); err != nil {
			return err
		}
		if first.Valid {
			if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, id); err != nil {
				return err
			}
			if err := keepNotes(ctx, tx, id, first.Int64); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = 0, tool_call_count = 0 WHERE id = ?`, id)
		if err != nil {
			return err
		}
		counted, err := result.RowsAffected()
		emptied = first.Valid || counted > 0
		return err
	})
	if err == nil && emptied {
		s.changed(id)
	}
	return err
}

func (s *store) ActiveIDs(ctx context.Context, id string) ([]int64, error) {
	var ids []int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 ORDER BY id`, id)
		if err != nil {
			return err
		}
		ids, err = collectIDs(rows)
		return err
	})
	return ids, err
}

func (s *store) Watermark(ctx context.Context, id string) (int64, error) {
	var last int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE session_id = ? AND active = 1`, id).Scan(&last)
	})
	return last, err
}

func (s *store) Live(ctx context.Context, id string, message int64) (int64, error) {
	if message <= 0 {
		return 0, nil
	}
	var live int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		// Each copy shares the same message_uid, so a single active row with matching UID and role identifies the compacted copy.
		err := db.QueryRowContext(ctx, `SELECT CASE WHEN o.active = 1 THEN o.id ELSE (SELECT CASE WHEN COUNT(*) = 1 THEN MIN(c.id) ELSE 0 END
			FROM messages c WHERE c.session_id = o.session_id AND c.message_uid = o.message_uid AND c.role = o.role AND c.active = 1) END
			FROM messages o WHERE o.id = ? AND o.session_id = ?`, message, id).Scan(&live)
		if errors.Is(err, sql.ErrNoRows) {
			live = 0
			return nil
		}
		return err
	})
	return live, err
}

func (s *store) LatestRow(ctx context.Context, id string, r sessionsv1.Role, offset int, text bool) (int64, error) {
	if id == "" || offset < 0 || r != sessionsv1.Role_ROLE_USER && r != sessionsv1.Role_ROLE_ASSISTANT {
		return 0, nil
	}
	// Whitespace-only content counts as blank when non-empty text is requested.
	filter := ""
	if text {
		filter = ` AND content IS NOT NULL AND TRIM(content) <> ''`
	}
	var row int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		err := db.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND role = ? AND active = 1`+filter+
			` ORDER BY id DESC LIMIT 1 OFFSET ?`, id, roles()[r], offset).Scan(&row)
		if errors.Is(err, sql.ErrNoRows) {
			row = 0
			return nil
		}
		return err
	})
	return row, err
}

func (s *store) LastRole(ctx context.Context, id string) (sessionsv1.Role, error) {
	return s.roleRead(ctx, func(db *sql.DB) (string, error) { return tailRole(ctx, db, id) })
}

func (s *store) RoleOf(ctx context.Context, id string, message int64) (sessionsv1.Role, error) {
	return s.roleRead(ctx, func(db *sql.DB) (string, error) { return rowRole(ctx, db, id, message) })
}

// roleRead maps the stored role string from read into sessionsv1.Role, returning ROLE_UNSPECIFIED if empty.
func (s *store) roleRead(ctx context.Context, read func(db *sql.DB) (string, error)) (sessionsv1.Role, error) {
	found := sessionsv1.Role_ROLE_UNSPECIFIED
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		name, err := read(db)
		if err != nil {
			return err
		}
		found = role(name)
		return nil
	})
	if err != nil {
		return sessionsv1.Role_ROLE_UNSPECIFIED, err
	}
	return found, nil
}

func (s *store) HasPlatformID(ctx context.Context, id, platform string) (bool, error) {
	if id == "" || platform == "" {
		return false, nil
	}
	var held bool
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, hasPlatformQuery, id, platform).Scan(&held)
	})
	return held, err
}

func (s *store) PullRequests(ctx context.Context, ids []string) ([]sessions.PullHit, error) {
	var asked []string
	for _, id := range ids {
		if id != "" && !slices.Contains(asked, id) {
			asked = append(asked, id)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	type hit struct {
		row int64
		sessions.PullHit
	}
	var found []hit
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		found = found[:0]
		for _, group := range chunks(asked) {
			rows, err := db.QueryContext(ctx, `SELECT id, session_id, COALESCE(content, '') FROM messages WHERE session_id IN (`+marks(len(group))+`)
				AND role = 'tool' AND content LIKE '%/pull/%'`, strings2any(group)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var h hit
				if err := rows.Scan(&h.row, &h.Session, &h.Text); err != nil {
					rows.Close()
					return err
				}
				found = append(found, h)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Sort combined chunk results by row ID ascending (oldest first).
	slices.SortFunc(found, func(a, b hit) int { return cmp.Compare(a.row, b.row) })
	out := make([]sessions.PullHit, len(found))
	for i, h := range found {
		out[i] = h.PullHit
	}
	return out, nil
}
