package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// LabelHidden sets id's title as a user title and hides every session in its conversation under the epoch fence,
// notifying watchers of all modified sessions.
func (s *store) LabelHidden(ctx context.Context, epoch authority.Epoch, id, title string) error {
	if err := authority.Identity("session_id", id); err != nil {
		return err
	}
	title, err := sessions.SanitizeTitle(title)
	if err != nil {
		return err
	}
	// Store empty titles as NULL with a NULL title_source.
	var stored, source any
	if title != "" {
		stored, source = title, sessions.TitleUser
	}
	var touched []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		if err := s.fence(ctx, tx, epoch); err != nil {
			return err
		}
		var profile string
		var current sql.NullString
		var hidden bool
		err := tx.QueryRowContext(ctx, `SELECT profile, title, hidden <> 0 FROM sessions WHERE id = ?`, id).Scan(&profile, &current, &hidden)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		scope, err := lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, member := range scope {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		// Preserve the hidden Bot Session title because bots look up their session by title.
		if current.String == sessions.BotChat && hidden && title != sessions.BotChat {
			return &sessions.BotChatLocked{Session: id}
		}
		if title != "" {
			var holder string
			switch err := tx.QueryRowContext(ctx, `SELECT id FROM sessions WHERE profile = ? AND title = ? AND id <> ? ORDER BY started_at, id LIMIT 1`,
				profile, title, id).Scan(&holder); {
			case err == nil:
				return &sessions.TitleConflict{Title: title, Holder: holder}
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		titled, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ? AND (title IS NOT ? OR title_source IS NOT ?)`,
			stored, source, id, stored, source)
		if err != nil {
			return err
		}
		if n, err := titled.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			touched = append(touched, id)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE hidden = 0 AND conversation_id = (SELECT conversation_id FROM sessions
			WHERE id = ?)`, id)
		if err != nil {
			return err
		}
		shown, err := collect(rows)
		if err != nil || len(shown) == 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hidden = 1 WHERE hidden = 0 AND conversation_id = (SELECT conversation_id FROM sessions
			WHERE id = ?)`, id); err != nil {
			return err
		}
		for _, member := range shown {
			if !slices.Contains(touched, member) {
				touched = append(touched, member)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return nil
}
