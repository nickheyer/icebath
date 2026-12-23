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

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SetUserText, Deactivate, DeactivateKind, and Restamp mutate message rows in a single write transaction, triggering revision updates,
// failing with *sessions.Elsewhere when owned by another live process, and returning no error on missing sessions.

func (s *store) SetUserText(ctx context.Context, id string, message int64, text string, metadata map[string]any) (bool, error) {
	if id == "" || message <= 0 {
		return false, nil
	}
	// Non-nil metadata patches display metadata and clears api_content. Empty metadata skips patching while nil leaves both unchanged.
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
		// Inactive rows stay unchanged so transcript revision does not advance unnecessarily.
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
	name := roles()[r]
	if id == "" || text == "" || display == "" || name == "" {
		return false, nil
	}
	encoded, err := metadataText(metadata)
	if err != nil {
		return false, err
	}
	return s.editRows(ctx, id, false, func(tx *sql.Tx) (int64, error) {
		// Target only the newest active row with matching role and exact normalized text from insertion.
		return rowsChanged(ctx, tx, `UPDATE messages SET display_kind = ?, display_metadata = NULLIF(?, '') WHERE id = (SELECT id FROM messages
			WHERE session_id = ? AND role = ? AND content = ? AND active = 1 ORDER BY id DESC LIMIT 1)`, strings.ToValidUTF8(display, "�"), encoded,
			id, name, strings.ToValidUTF8(text, "�"))
	})
}

// editRows updates rows for a session in a single transaction and reports whether any row changed.
func (s *store) editRows(ctx context.Context, id string, counts bool, edit func(tx *sql.Tx) (int64, error)) (bool, error) {
	changed, err := s.editCount(ctx, id, counts, edit)
	return changed > 0, err
}

// editCount updates rows for a session inside a single write transaction (refusing *sessions.Elsewhere for live foreign owners),
// recalculates session counts when requested, and notifies session watchers after commit.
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

// bareMarkers clears stored content on tool-calling assistant replies matching contexts.BareMarker (scoped by profile if set),
// preserving calls, state, slot, and counts while skipping sessions owned by other live processes.
func (s *store) bareMarkers(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	progress("Looking for replies saved as a bare tool marker...", sessions.ToneSaid)
	of, args := "", []any{}
	if profile := r.GetProfile(); profile != "" {
		of, args = " AND session_id IN (SELECT id FROM sessions WHERE profile = ?)", []any{profile}
	}
	// find returns row IDs and session IDs for matching bare-marker replies.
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
	// Inspect and back up through the writer handle so rollback-journal readers do not reject writes.
	db, done, err := s.writing(ctx)
	if err != nil {
		return err
	}
	path := s.currentPath()
	ids, in, err := find(db)
	if err == nil && len(ids) > 0 && !r.GetDryRun() && r.GetBackup() {
		backup := fmt.Sprintf("%s.pre-clean-markers-backup-%s", path, time.Now().Format("20060102_150405"))
		if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, backup); err == nil {
			progress("  Backed up the database to "+backup+".", sessions.ToneSaid)
		}
	}
	done()
	if err != nil {
		return translate(path, err)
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
		// Check ownership once per session within the clearing transaction.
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
		progress("  Skipped replies in "+strs.Count(len(spared), "session")+" currently running in another process.", sessions.ToneWarn)
	}
	if len(ids) == 0 {
		return &sessions.Unneeded{Text: "No reply was cleared. The sessions with these replies are running in another process."}
	}
	s.changed(cleared...)
	progress("Cleared the text of "+strs.Count(len(ids), "reply")+" in "+strs.Count(len(cleared), "session")+".", sessions.ToneGood)
	return nil
}

// metadataText marshals display metadata as a JSON object string (or empty for nil), rejecting non-JSON values with invalid_params.
func metadataText(metadata map[string]any) (string, error) {
	if len(metadata) == 0 {
		return "", nil
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		return "", fault.Refuse(fault.ReasonInvalidParams, "metadata", "display metadata cannot be serialized as JSON")
	}
	return string(data), nil
}
