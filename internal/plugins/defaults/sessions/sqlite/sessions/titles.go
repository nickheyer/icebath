package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (s *store) Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error) {
	var session *sessionsv1.Session
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		session, err = titled(ctx, db, profile, strings.TrimSpace(title))
		return err
	})
	if err != nil {
		return nil, err
	}
	s.owners(session)
	return session, nil
}

// titled finds the latest session matching title in profile (or across profiles if empty). Numbered continuations ("Name #2") win over
// exact matches, except for sessions.BotChat, which requires an exact match and skips intentionally archived sessions.
func titled(ctx context.Context, db querier, profile, title string) (*sessionsv1.Session, error) {
	if title == "" {
		return nil, sessions.ErrNotFound
	}
	scope, args := "", []any{}
	if profile != "" {
		scope, args = " AND profile = ?", []any{profile}
	}
	exact := `SELECT id FROM sessions WHERE title = ?` + scope
	if title == sessions.BotChat {
		exact += ` AND NOT ` + releasedSQL("sessions")
	}
	var id string
	err := db.QueryRowContext(ctx, exact+` ORDER BY started_at DESC LIMIT 1`, append([]any{title}, args...)...).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if title != sessions.BotChat {
		var numbered string
		err := db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE title LIKE ? ESCAPE '\'`+scope+` ORDER BY started_at DESC LIMIT 1`,
			append([]any{escapeLike(title) + " #%"}, args...)...).Scan(&numbered)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if numbered != "" {
			id = numbered
		}
	}
	if id == "" {
		return nil, sessions.ErrNotFound
	}
	return get(ctx, db, id)
}

// releasedSQL matches sessions that were explicitly archived rather than auto-archived by the idle sweep. Explicitly archived Bot
// Sessions relinquish the BotChat title.
func releasedSQL(alias string) string {
	return "(" + alias + ".archived <> 0 AND " + alias + ".auto_archived = 0)"
}

func (s *store) SetTitle(ctx context.Context, id, title, source string) (string, error) {
	var stored, freed string
	err := s.write(ctx, func(tx *sql.Tx) error {
		stored, freed = "", ""
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Clear title on any existing holder in this profile before assigning it here so watchers are notified of both sessions.
		if clean, err := sessions.SanitizeTitle(title); err == nil && clean != "" {
			if freed, err = titleHolderOf(ctx, tx, id, clean); err != nil {
				return err
			}
		}
		var err error
		if stored, err = s.setTitle(ctx, tx, id, title, source); err != nil {
			return err
		}
		if stored == "" {
			freed = ""
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if freed != "" {
		s.changed(id, freed)
	} else {
		s.changed(id)
	}
	return stored, nil
}

// setTitle updates a session's title if permitted by source precedence (TitleDerived < TitleLLM < TitleUser). Hidden BotChat sessions
// cannot be renamed; empty titles clear title and title_source.
func (s *store) setTitle(ctx context.Context, tx *sql.Tx, id, title, source string) (string, error) {
	if sessions.TitleRank(source) < 0 {
		return "", unknownSource(source)
	}
	title, err := sessions.SanitizeTitle(title)
	if err != nil {
		return "", err
	}
	var current, currentSource sql.NullString
	var hidden bool
	err = tx.QueryRowContext(ctx, `SELECT title, title_source, hidden <> 0 FROM sessions WHERE id = ?`, id).Scan(&current, &currentSource, &hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return "", sessions.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	// Bot Sessions are resolved by exact title; renaming a hidden one would orphan it.
	if current.String == sessions.BotChat && hidden && title != sessions.BotChat {
		if source == sessions.TitleUser {
			return "", &sessions.BotChatLocked{Session: id}
		}
		return "", nil
	}
	if source != sessions.TitleUser && current.Valid && titleRank(currentSource) >= sessions.TitleRank(source) {
		return "", nil
	}
	if title == "" {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, id)
		return "", err
	}
	holder, err := titleHolderOf(ctx, tx, id, title)
	if err != nil {
		return "", err
	}
	if holder != "" {
		if err := s.freeTitle(ctx, tx, id, holder, title); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ?`, title, source, id); err != nil {
		return "", err
	}
	return title, nil
}

// freeTitle reclaims title from holder if holder is a compression ancestor (preserving title_source), an explicitly archived BotChat
// session, or an empty ended unarchived visible ghost session; otherwise returns *sessions.TitleConflict.
func (s *store) freeTitle(ctx context.Context, tx *sql.Tx, id, holder, title string) error {
	ancestor, err := compressionAncestor(ctx, tx, holder, id)
	if err != nil {
		return err
	}
	release := `UPDATE sessions SET title = NULL WHERE id = ?`
	if !ancestor {
		var ghost, released bool
		err = tx.QueryRowContext(ctx, `SELECT message_count = 0 AND ended_at IS NOT NULL AND archived = 0 AND hidden = 0 AND NOT EXISTS
			(SELECT 1 FROM messages m WHERE m.session_id = sessions.id), `+releasedSQL("sessions")+` FROM sessions WHERE id = ?`, holder).
			Scan(&ghost, &released)
		if err != nil {
			return err
		}
		if !ghost && (title != sessions.BotChat || !released) {
			return &sessions.TitleConflict{Title: title, Holder: holder}
		}
		release = `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`
	}
	if err := s.check(ctx, tx, holder, false); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, release, holder)
	return err
}

// compressionAncestor reports whether ancestor appears in descendant's continuation chain within sessions.ChainLimit hops.
func compressionAncestor(ctx context.Context, q querier, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false, nil
	}
	at := descendant
	climbed := map[string]bool{descendant: true}
	for range sessions.ChainLimit {
		var parent string
		err := q.QueryRowContext(ctx, `SELECT p.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id
			WHERE c.id = ? AND c.relation = ? AND p.end_reason = ?`, at, sessions.RelationContinuation, sessions.EndCompression).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if parent == ancestor {
			return true, nil
		}
		if climbed[parent] {
			return false, nil
		}
		climbed[parent] = true
		at = parent
	}
	return false, nil
}

// titleHolderOf returns another session id in the same profile holding title, or "".
func titleHolderOf(ctx context.Context, q querier, id, title string) (string, error) {
	var holder string
	err := q.QueryRowContext(ctx, `SELECT o.id FROM sessions o JOIN sessions me ON me.id = ? WHERE o.profile = me.profile AND o.title = ?
		AND o.id <> me.id`, id, title).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return holder, err
}

// unknownSource rejects unrecognized title_source values.
func unknownSource(source string) error {
	return fault.Refuse(fault.ReasonInvalidParams, "title_source", fmt.Sprintf("%q is not a valid title source (expected %s, %s, or %s).",
		source, sessions.TitleDerived, sessions.TitleLLM, sessions.TitleUser))
}

func (s *store) SetTitleSource(ctx context.Context, id, source string) (bool, error) {
	if sessions.TitleRank(source) < 0 {
		return false, unknownSource(source)
	}
	held, changed := false, false
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		held, changed, err = s.stampTitleSource(ctx, tx, id, source)
		return err
	})
	if err != nil {
		return false, err
	}
	// Skip notification when title_source is already set to source.
	if changed {
		s.changed(id)
	}
	return held, nil
}

func (s *store) RetitleBotChat(ctx context.Context, id, title string) (bool, error) {
	title, err := sessions.SanitizeTitle(title)
	if err != nil {
		return false, err
	}
	// Empty titles clear both title and title_source.
	var stored, source any
	if title != "" {
		stored, source = title, sessions.TitleUser
	}
	var touched []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		var current sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ?`, id).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case current.String != sessions.BotChat:
			return nil
		}
		// Unhiding applies to the entire conversation lineage, so check ownership across every segment.
		scope, err := lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, member := range scope {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		if title != "" {
			holder, err := titleHolderOf(ctx, tx, id, title)
			if err != nil {
				return err
			}
			if holder != "" {
				return &sessions.TitleConflict{Title: title, Holder: holder}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ? AND title = ?`, stored, source, id,
			sessions.BotChat); err != nil {
			return err
		}
		touched = append(touched, id)
		for _, chunk := range chunks(scope) {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE hidden <> 0 AND id IN (`+marks(len(chunk))+`)`, strings2any(chunk)...)
			if err != nil {
				return err
			}
			shown, err := collect(rows)
			if err != nil {
				return err
			}
			if len(shown) == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hidden = 0 WHERE id IN (`+marks(len(shown))+`)`, strings2any(shown)...); err != nil {
				return err
			}
			for _, member := range shown {
				if member != id {
					touched = append(touched, member)
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return len(touched) > 0, nil
}

func (s *store) TitleHolder(ctx context.Context, profile, title, excluding string) (string, error) {
	if strings.TrimSpace(title) == "" {
		return "", nil
	}
	var holder string
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		holder = ""
		err := db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE profile = ? AND title = ? AND id <> ? LIMIT 1`, profile, title, excluding).
			Scan(&holder)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return holder, nil
}

// retireBotChat clears the BotChat title and unhides all segments in id's conversation when explicitly archived. Returns modified
// session ids.
func retireBotChat(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	scope, err := lineage(ctx, tx, id)
	if err != nil || len(scope) == 0 {
		return nil, err
	}
	var held []string
	for _, chunk := range chunks(scope) {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE title = ? AND id IN (`+marks(len(chunk))+`)`,
			append([]any{sessions.BotChat}, strings2any(chunk)...)...)
		if err != nil {
			return nil, err
		}
		found, err := collect(rows)
		if err != nil {
			return nil, err
		}
		held = append(held, found...)
	}
	if len(held) == 0 {
		return nil, nil
	}
	for _, chunk := range chunks(scope) {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET hidden = 0 WHERE hidden <> 0 AND id IN (`+marks(len(chunk))+`)`,
			strings2any(chunk)...); err != nil {
			return nil, err
		}
	}
	for _, chunk := range chunks(held) {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id IN (`+marks(len(chunk))+`)`,
			strings2any(chunk)...); err != nil {
			return nil, err
		}
	}
	return held, nil
}

func (s *store) NextTitle(ctx context.Context, profile, base string) (string, error) {
	var next string
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		var err error
		next, err = nextTitle(ctx, db, profile, base)
		return err
	})
	if err != nil {
		return "", err
	}
	return next, nil
}

// nextTitle returns the next available numbered title (such as "Base #3") in profile, or base itself if unused.
func nextTitle(ctx context.Context, q querier, profile, base string) (string, error) {
	if head, _, ok := sessions.NumberedTitle(base); ok {
		base = head
	}
	rows, err := q.QueryContext(ctx, `SELECT title FROM sessions WHERE profile = ? AND (title = ? OR title LIKE ? ESCAPE '\')`, profile, base,
		escapeLike(base)+" #%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	highest, any := 1, false
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return "", err
		}
		any = true
		if _, n, ok := sessions.NumberedTitle(title); ok && n > highest {
			highest = n
		}
	}
	if err := rows.Err(); err != nil || !any {
		return base, err
	}
	return fmt.Sprintf("%s #%d", base, highest+1), nil
}
