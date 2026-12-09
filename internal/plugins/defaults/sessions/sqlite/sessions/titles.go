package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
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

// titled returns the latest session with the title in the profile, or in any profile when the profile is empty. The latest numbered
// continuation, such as "Name #2", wins over an exact match. The Bot Session title is the exception: the bot finds its Bot Session by that
// exact title, so the title resolves to the session that holds it exactly and never to a numbered one, and it skips a Bot Session that
// was archived on purpose, which retired it, so the bot makes a fresh one. Every other archived title still resolves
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

// releasedSQL returns an SQL condition over the sessions alias that holds for a session archived on purpose: archived, and not by the idle
// sweep, whose archive comes off again when the session is resumed. A Bot Session archived on purpose no longer holds the Bot Session title,
// hidden or not, so a lookup skips it and a new Bot Session takes the title from it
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
		// The session that holds the title before the write gives it up when the title lands here, so the watchers hear of it too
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

// setTitle sets the title in the transaction and returns the stored title, which is empty when it stored none. The source ranks the title:
// an automatic title lands only on a session with no title or with a title of lower rank, as titleRank ranks the stored source, so a title
// without a source ranks as a user title and a source outside the vocabulary as a derived one, and a user title always lands. The title of
// a bot's hidden Bot Session never changes, and a user title for it is refused with a *sessions.BotChatLocked. Another session of the
// profile with the title gives the title up as freeTitle says, or the title is refused with a *sessions.TitleConflict. An empty title
// clears the title and its source. A source other than TitleDerived, TitleLLM and TitleUser is refused before anything is read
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
	// The bot finds its Bot Session by the title, so a rename would lose the bot's conversation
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

// freeTitle takes the title off the holder in the transaction, so the session id can take it, or refuses it with a *sessions.TitleConflict
// that names the holder. The holder gives the title up when it is a compression ancestor of the session, as the title passes down the
// chain, and then keeps the source the title had, as a continuation's parent keeps it; when the title is the Bot Session title and the
// holder was archived on purpose, which retired it; and when the holder is a ghost, a shown session that ended with no message and no
// archive, which the lists leave out, so nobody could find it to free the title. The ancestor rule is asked first, and a retired or ghost
// holder loses the source with the title. The title is taken only while no other live process runs the holder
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

// compressionAncestor reports whether the compression chain of descendant passed through ancestor before it: the climb from descendant
// over continuations of sessions that ended for compression reaches ancestor within sessions.ChainLimit steps. A session is no ancestor of
// itself, and a branch, a fork or a subagent of a compressed session is no step of the climb, because it does not continue its parent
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

// titleHolderOf returns the session other than id that holds the title in the profile of id, or an empty string when none does. Titles
// are unique within a profile, so one session at most holds it
func titleHolderOf(ctx context.Context, q querier, id, title string) (string, error) {
	var holder string
	err := q.QueryRowContext(ctx, `SELECT o.id FROM sessions o JOIN sessions me ON me.id = ? WHERE o.profile = me.profile AND o.title = ?
		AND o.id <> me.id`, id, title).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return holder, err
}

// unknownSource refuses a title source other than TitleDerived, TitleLLM and TitleUser as invalid parameters, so no session holds a source
// that ranks nowhere
func unknownSource(source string) error {
	return fault.Refuse(fault.ReasonInvalidParams, "title_source", fmt.Sprintf("%q is not a title source, which is one of %s, %s and %s.",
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
	// The source the title has already is written again by nobody, and nobody is told of it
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
	// An empty title clears the title, which then has no source either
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
		// The hidden mark applies to the whole conversation, as Mark applies it, so every session of it is checked for its owner and shown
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

// retireBotChat retires the Bot Session title in the conversation of the session, inside the transaction of a deliberate archive, which
// checked the owners of the conversation. When a session of the conversation holds the Bot Session title, every session of it stops being
// hidden and each one that holds the title loses the title and its source, so the conversation is an ordinary archived one, listed among
// the archived sessions, and the bot makes a fresh Bot Session at its next message. It retires the title whether or not the conversation
// was archived before, and returns the sessions it took the title from. The idle sweep and the archive by filter never run it, so a
// conversation they archived keeps the title for the bot to take up again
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

// nextTitle returns the next free numbered title, such as "Base #3", in the base title lineage among the profile sessions. A numbered base
// counts as its plain title, and titles are unique within a profile, so other profiles do not count. The plain base title comes back when
// no profile session uses it or a numbered form of it.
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
