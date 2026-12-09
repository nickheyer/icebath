package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The row edits of sessions.Rows: each changes rows of one session in one write, moves the transcript revision through the row trigger
// when it changes a row, and refuses with *sessions.Elsewhere while another live process runs the session. A session the store does not
// have changes nothing and is no error

func (s *store) SetUserText(ctx context.Context, id string, message int64, text string, metadata map[string]any) (bool, error) {
	if id == "" || message <= 0 {
		return false, nil
	}
	// Metadata that is not nil merges into the row's display metadata and clears the text the model was sent. Empty metadata merges
	// nothing, and nil metadata leaves both as they are
	var patch *string
	if metadata != nil {
		encoded, err := metadataText(metadata)
		if err != nil {
			return false, err
		}
		patch = &encoded
	}
	return s.editRows(ctx, id, false, func(tx *sql.Tx) (int64, error) { return rewriteUser(ctx, tx, id, message, text, patch) })
}

func (s *store) Deactivate(ctx context.Context, id string, message int64) (bool, error) {
	if id == "" || message <= 0 {
		return false, nil
	}
	held := false
	_, err := s.editRows(ctx, id, true, func(tx *sql.Tx) (int64, error) {
		var active int
		err := tx.QueryRowContext(ctx, `SELECT active FROM messages WHERE id = ? AND session_id = ?`, message, id).Scan(&active)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			held = false
			return 0, nil
		case err != nil:
			return 0, err
		}
		// A row that is already inactive stays as it is, so the transcript revision does not move for it
		held = true
		if active == 0 {
			return 0, nil
		}
		return rowsChanged(ctx, tx, `UPDATE messages SET active = 0 WHERE id = ?`, message)
	})
	return held && err == nil, err
}

func (s *store) DeactivateKind(ctx context.Context, id, display string) (int, error) {
	if id == "" || display == "" {
		return 0, nil
	}
	changed, err := s.editCount(ctx, id, true, func(tx *sql.Tx) (int64, error) {
		return rowsChanged(ctx, tx, `UPDATE messages SET active = 0 WHERE session_id = ? AND display_kind = ? AND active = 1`, id,
			strings.ToValidUTF8(display, "�"))
	})
	return int(changed), err
}

func (s *store) Restamp(ctx context.Context, id string, r sessionsv1.Role, text, display string, metadata map[string]any) (bool, error) {
	name := roles[r]
	if id == "" || text == "" || display == "" || name == "" {
		return false, nil
	}
	encoded, err := metadataText(metadata)
	if err != nil {
		return false, err
	}
	return s.editRows(ctx, id, false, func(tx *sql.Tx) (int64, error) {
		// The row is the newest active one with the role and exactly the text as insert stores it, which is the row a turn stored last for
		// that message
		return rowsChanged(ctx, tx, `UPDATE messages SET display_kind = ?, display_metadata = NULLIF(?, '') WHERE id = (SELECT id FROM messages
			WHERE session_id = ? AND role = ? AND content = ? AND active = 1 ORDER BY id DESC LIMIT 1)`, strings.ToValidUTF8(display, "�"), encoded,
			id, name, strings.ToValidUTF8(text, "�"))
	})
}

// editRows runs one edit of the session's rows in a write and reports whether it changed a row. See editCount
func (s *store) editRows(ctx context.Context, id string, counts bool, edit func(tx *sql.Tx) (int64, error)) (bool, error) {
	changed, err := s.editCount(ctx, id, counts, edit)
	return changed > 0, err
}

// editCount runs one edit of the session's rows in a write and returns how many rows it changed. The write first refuses with
// *sessions.Elsewhere while another live process runs the session, and a session the store does not have changes nothing. With counts, an
// edit that changed rows takes them out of the transcript, so the message and tool call counts of the session are counted again in the
// same write. The watchers of the session hear of a change once it commits
func (s *store) editCount(ctx context.Context, id string, counts bool, edit func(tx *sql.Tx) (int64, error)) (int64, error) {
	var changed int64
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		changed = 0
		if err := s.check(ctx, tx, id, false); err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				return nil
			}
			return err
		}
		var err error
		if changed, err = edit(tx); err != nil || changed == 0 || !counts {
			return err
		}
		return recount(ctx, tx, id)
	})
	if err != nil {
		return 0, err
	}
	if changed > 0 {
		s.changed(id)
	}
	return changed, nil
}

// bareMarkers clears the text of every stored reply that calls tools and whose text is a bare tool marker (contexts.BareMarker), in every
// state, in the sessions of the request's profile or of every profile when it names none (upstream purge_stale_tool_call_markers). Every
// read already shows such a reply without text, so the clearing ends the mending on each read. Only the text changes: the calls, the
// state, the slot and the counts of the session stay. A dry run tells the rows it would clear and writes nothing. With backup, the store is
// copied beside itself before the write, and only when a row will change. The replies of a session that another live process runs stay
// for that process, which alone writes its transcript
func (s *store) bareMarkers(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	progress("Looking for replies saved as a bare tool marker...", sessions.ToneSaid)
	of, args := "", []any{}
	if profile := r.GetProfile(); profile != "" {
		of, args = " AND session_id IN (SELECT id FROM sessions WHERE profile = ?)", []any{profile}
	}
	// find returns, in row order, each reply that is a bare marker and the session that stores it
	find := func(q querier) ([]int64, []string, error) {
		rows, err := q.QueryContext(ctx, `SELECT id, session_id, COALESCE(content, '') FROM messages WHERE role = 'assistant'
			AND tool_calls IS NOT NULL AND tool_calls <> ''`+of+` ORDER BY id`, args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		var ids []int64
		var in []string
		for rows.Next() {
			var id int64
			var session, content string
			if err := rows.Scan(&id, &session, &content); err != nil {
				return nil, nil, err
			}
			if contexts.BareMarker(content) {
				ids, in = append(ids, id), append(in, session)
			}
		}
		return ids, in, rows.Err()
	}
	// The look and the copy go through the writer, since the readers of a database with a rollback journal refuse every change
	db, done, err := s.writing(ctx)
	if err != nil {
		return err
	}
	ids, in, err := find(db)
	if err == nil && len(ids) > 0 && !r.GetDryRun() && r.GetBackup() {
		backup := fmt.Sprintf("%s.pre-clean-markers-backup-%s", s.path, time.Now().Format("20060102_150405"))
		if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, backup); err == nil {
			progress("  Backed up the database to "+backup+".", sessions.ToneSaid)
		}
	}
	done()
	if err != nil {
		return translate(s.path, err)
	}
	if len(ids) == 0 {
		return &sessions.Unneeded{Text: "No reply is saved as a bare tool marker, so there is nothing to clear."}
	}
	if r.GetDryRun() {
		listed := make([]string, len(ids))
		for i, id := range ids {
			listed[i] = strconv.FormatInt(id, 10)
		}
		rows := "row"
		if len(ids) != 1 {
			rows = strs.Plural(rows)
		}
		progress(fmt.Sprintf("Would clear the text of %s in %s: %s %s.", strs.Count(len(ids), "reply"), strs.Count(len(strs.Unique(in)), "session"),
			rows, strings.Join(listed, ", ")), sessions.ToneSaid)
		return nil
	}
	var cleared, spared []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		found, in, err := find(tx)
		if err != nil {
			return err
		}
		// Each session is checked once, in the write that clears its replies
		ids, cleared, spared = nil, nil, nil
		for i, id := range found {
			session := in[i]
			if slices.Contains(spared, session) {
				continue
			}
			if !slices.Contains(cleared, session) {
				err := s.check(ctx, tx, session, false)
				if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
					spared = append(spared, session)
					continue
				}
				if err != nil {
					return err
				}
				cleared = append(cleared, session)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = '' WHERE id = ?`, id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(spared) > 0 {
		progress("  The replies of "+strs.Count(len(spared), "session")+" stay as they are, because another terminal runs them.", sessions.ToneWarn)
	}
	if len(ids) == 0 {
		return &sessions.Unneeded{Text: "No reply was cleared. The sessions with these replies are running in another terminal."}
	}
	s.changed(cleared...)
	progress("Cleared the text of "+strs.Count(len(ids), "reply")+" in "+strs.Count(len(cleared), "session")+".", sessions.ToneGood)
	return nil
}

// metadataText returns the JSON object text a display_metadata column keeps for the metadata, and an empty text, which stores NULL, for no
// metadata. Metadata that is not JSON is an invalid_params refusal
func metadataText(metadata map[string]any) (string, error) {
	if len(metadata) == 0 {
		return "", nil
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "metadata", "the display metadata can't be stored as JSON")
	}
	return string(data), nil
}
