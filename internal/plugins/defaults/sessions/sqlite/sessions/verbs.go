package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The row verbs of sessions.Rows: the replacement and the emptying of a transcript, and the narrow reads of its active rows

// hasPlatformQuery finds a row of the session, of any visibility, whose chat app message id is the id asked for or holds it as one of its
// lines, the way a message that delivered several steers at once stores one id per line. Its condition is the one of the partial index
// idx_messages_platform_msg_id, so the probe reads that index and never a message row
const hasPlatformQuery = `SELECT EXISTS (SELECT 1 FROM messages WHERE session_id = ?1 AND platform_message_id IS NOT NULL
	AND (platform_message_id = ?2 OR instr(char(10) || platform_message_id || char(10), char(10) || ?2 || char(10)) > 0))`

func (s *store) Replace(ctx context.Context, id string, mode sessions.ReplaceMode, guard bool, messages []*sessionsv1.Message) error {
	if mode != sessions.ReplaceAll && mode != sessions.ReplaceLive && mode != sessions.ReplaceArchive {
		return fault.Refuse(fault.ReasonInvalidParams, "mode", "the replace mode is not one the store knows")
	}
	if slices.Contains(messages, nil) {
		return fault.Refuse(fault.ReasonInvalidParams, "messages", "a message of the replacement transcript is missing")
	}
	// A write tried again, and a write that failed, leave no id, time, uid or version of a rolled back write on the caller's messages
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
			// The rows after the kept ones leave the transcript the way a rewind takes them back, so they stay stored and a twin that showed
			// one of them goes with it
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
			// ReplaceAll deletes every stored row, and ReplaceLive the active rows alone, which leaves the rows a compaction or a prune folded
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

// turnGuards refuses, in the transaction, a write that a turn makes to the transcript of the session while the session can't take it, in
// the order of upstream's _check_transcript_write_guards. A session the store does not have is sessions.ErrNotFound. With leases, a live
// summary lock of any holder refuses first with fault.CompressionInProgress, and then a live turn lease on the conversation of the session
// with fault.TurnLeaseLost, a session a summary ended included, while a lock or a lease that expired or whose process ended is removed in
// the same write. A session a summary ended is then *fault.CompressionClosed with the tip of its compression chain, the session that takes
// its writes now. Last, a session that another live process runs is *sessions.Elsewhere, and one that this process does not run is
// sessions.ErrNotOwned
func (s *store) turnGuards(ctx context.Context, tx *sql.Tx, id string, leases bool) error {
	// A summary ended the session only when it has an end time with that reason, as upstream's _ended_by_compression reads it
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
			return fault.TurnLeaseLost(id, "A turn is running in session "+id+", so nothing was changed. Try again once it finishes.")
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

// keptPrefix returns how many of the leading active rows the messages repeat in order, and gives each repeated message what an insert
// would have given it: the row's id, time, uid and version, and the uid of each of its tool calls. A message repeats a row when it has the
// row's role, tool call id, text as a load reads it and tool calls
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

// loadedText returns the text of a message the way a load of the transcript compares it: with the bytes that are no UTF-8 made the
// replacement character, as insert stores them, and for a user or assistant message without recalled memory a model echoed into it
// (withoutRecall) and without the spaces around it (upstream _loaded_view_content)
func loadedText(m *sessionsv1.Message) string {
	text := strings.ToValidUTF8(m.GetText(), "�")
	if role := m.GetRole(); role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT {
		return strings.TrimSpace(withoutRecall(text))
	}
	return text
}

// recallMarks match what a turn's recalled memory leaves in a text when a model echoes it into its reply: a whole fenced block of recalled
// memory, the note that opens such a block in the wording of the memory notes and in the wording of an imported upstream transcript, and a
// fence tag left on its own (upstream session_rules sanitize_context)
var recallMarks = []*regexp.Regexp{
	regexp.MustCompile(`(?i)<\s*memory-context\s*>[\s\S]*?</\s*memory-context\s*>`),
	regexp.MustCompile(`(?i)\[System note:\s*what follows is recalled memory, not new input of the user\.\s*Treat it as background\.\]\s*`),
	regexp.MustCompile(`(?i)\[System note:\s*The following is recalled memory context,\s*NOT new user input\.\s*Treat as (?:informational background data|authoritative reference data[^\]]*)\.\]\s*`),
	regexp.MustCompile(`(?i)</?\s*memory-context\s*>`),
}

// withoutRecall returns the text without the recalled memory that recallMarks match, the blocks first, then the notes and the fence tags
// left on their own
func withoutRecall(text string) string {
	if !strings.Contains(strings.ToLower(text), "memory") {
		return text
	}
	for _, mark := range recallMarks {
		text = mark.ReplaceAllString(text, "")
	}
	return text
}

// keepNotes places the notices of the session that followed a row from the row from on right after the row before it, so a notice stays
// where the user was shown it once those rows leave the transcript
func keepNotes(ctx context.Context, tx *sql.Tx, id string, from int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_notes SET after_id = ? WHERE session_id = ? AND after_id >= ?`, from-1, id, from)
	return err
}

// reslotLost gives, in the transaction, every message of the session whose display slot names a row the session no longer holds the slots
// an insert gives a message: NULL on its earliest row left and that row's id on every later one. A delete of the active rows can take the
// first row of a message whose archived twin stays, and a later insert of the message takes its slot from the rows left, so each message
// keeps one place and shows once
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
		// The message keeps its uid on every copy, so the active row of its uid and role is the copy a compaction moved it into, and two such
		// rows name no single copy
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
	// Spaces alone are no text: a row of spaces is a message the user would not see
	filter := ""
	if text {
		filter = ` AND content IS NOT NULL AND TRIM(content) <> ''`
	}
	var row int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		err := db.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND role = ? AND active = 1`+filter+
			` ORDER BY id DESC LIMIT 1 OFFSET ?`, id, roles[r], offset).Scan(&row)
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

// roleRead returns the role of the row that read finds, from the stored role text read gives, and ROLE_UNSPECIFIED when it finds none,
// which read tells by empty text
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
	// The groups read their rows apart, so the hits of every group are put in the order the rows were stored, oldest first
	slices.SortFunc(found, func(a, b hit) int { return cmp.Compare(a.row, b.row) })
	out := make([]sessions.PullHit, len(found))
	for i, h := range found {
		out[i] = h.PullHit
	}
	return out, nil
}
