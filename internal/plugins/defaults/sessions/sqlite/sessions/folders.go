package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Queries for distinct working directories and skill-scaffolded session titles.

// endStamp returns the expression evaluating to a session's trusted ended_at, falling back to started_at, or -1 if neither is in the
// trust window.
var endStamp = sync.OnceValue(func() string {
	return `CASE WHEN ` + trusted("ended_at") + ` THEN ended_at WHEN ` + trusted("started_at") + ` THEN started_at ELSE -1 END`
})

func (s *store) Folders(ctx context.Context, profile string, archived bool) ([]sessions.Folder, error) {
	// Count every session (including subagents, branches, continuations, and hidden rows); ignore whitespace-only cwd values while preserving tabs.
	where, args := []string{`cwd IS NOT NULL`, `TRIM(cwd) <> ''`}, []any{}
	if profile != "" {
		where, args = append(where, `profile = ?`), append(args, profile)
	}
	if !archived {
		where = append(where, `archived = 0`)
	}
	var out []sessions.Folder
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		rows, err := db.QueryContext(ctx, `SELECT cwd, COUNT(*), MAX(`+endStamp()+`) FROM sessions`+whereSQL(where)+` GROUP BY cwd ORDER BY cwd`,
			args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var folder sessions.Folder
			var newest float64
			if err := rows.Scan(&folder.Path, &folder.Sessions, &newest); err != nil {
				return err
			}
			if newest >= 0 {
				folder.Last = fromSeconds(newest)
			}
			out = append(out, folder)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// openingSQL resolves the ID of the first non-model-only user message in session s's conversation.
const openingSQL = `(SELECT f.id FROM messages f WHERE f.session_id = COALESCE(NULLIF(s.conversation_id, ''), s.id) AND f.role = 'user'
	AND f.content IS NOT NULL AND f.model_only = 0 ORDER BY f.timestamp, f.id LIMIT 1)`

func (s *store) SkillTitled(ctx context.Context, profile string, limit int) ([]sessions.SkillTitled, error) {
	// Match conversations with an opening user message starting with an exact skill or auto-skill prefix.
	where := []string{`COALESCE(s.title, '') <> ''`, `(substr(m.content, 1, ?) = ? OR substr(m.content, 1, ?) = ?)`}
	args := []any{utf8.RuneCountInString(sessions.SkillPrefix), sessions.SkillPrefix, utf8.RuneCountInString(sessions.AutoSkillPrefix),
		sessions.AutoSkillPrefix}
	if profile != "" {
		where, args = append(where, `s.profile = ?`), append(args, profile)
	}
	// Pass limit directly to SQLite LIMIT (0 returns no rows; negative values return all rows).
	query := `SELECT s.id, s.title, s.title_source, m.content FROM sessions s JOIN messages m ON m.id = ` + openingSQL + whereSQL(where) +
		` ORDER BY s.started_at DESC, s.id DESC LIMIT ?`
	args = append(args, limit)
	var out []sessions.SkillTitled
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		out = nil
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var found sessions.SkillTitled
			var source sql.NullString
			if err := rows.Scan(&found.ID, &found.Title, &source, &found.First); err != nil {
				return err
			}
			found.Source = sourceOf(source)
			out = append(out, found)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// sourceOf normalizes a stored title source, defaulting missing values to user and unknown values to derived.
func sourceOf(stored sql.NullString) string {
	switch titleRank(stored) {
	case sessions.TitleRank(sessions.TitleUser):
		return sessions.TitleUser
	case sessions.TitleRank(sessions.TitleLLM):
		return sessions.TitleLLM
	}
	return sessions.TitleDerived
}

// skillTitle derives and sanitizes a title from a skill-scaffolded opening message, returning "" if parsing or sanitization fails.
func skillTitle(first string) string {
	described, ok := sessions.DescribeSkill(first, " ")
	if !ok {
		return ""
	}
	title, err := sessions.SanitizeTitle(sessions.DeriveTitle(described, ""))
	if err != nil {
		return ""
	}
	return title
}

// reflects reports whether stored already matches title or a numbered variant of title.
func reflects(stored, title string) bool {
	if stored == title {
		return true
	}
	base, _, ok := sessions.NumberedTitle(stored)
	return ok && base == title
}

// retitling pairs a skill-titled session with its newly derived title.
type retitling struct {
	session sessions.SkillTitled
	title   string
}

// retitleSkills regenerates derived or LLM titles for skill-opened sessions in the requested profile (or all profiles if empty),
// preserving user-set titles and matching numbered titles.
func (s *store) retitleSkills(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	// Scan all matching sessions rather than only recent ones so no stale title is missed.
	found, err := s.SkillTitled(ctx, r.GetProfile(), -1)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &sessions.Unneeded{Text: "No titled sessions opened with a skill; nothing to retitle."}
	}
	var due []retitling
	given := 0
	for _, session := range found {
		if session.Source == sessions.TitleUser {
			given++
			continue
		}
		if title := skillTitle(session.First); title != "" && !reflects(session.Title, title) {
			due = append(due, retitling{session: session, title: title})
		}
	}
	if given == len(found) {
		return &sessions.Unneeded{Text: "All titled sessions opened with a skill already have user-set titles; nothing to retitle."}
	}
	progress(strs.Count(len(found), "titled session")+" opened with a skill.", sessions.ToneSaid)
	if given > 0 {
		if given == 1 {
			progress("  1 has a user-set title (unchanged).", sessions.ToneSaid)
		} else {
			progress(fmt.Sprintf("  %d have user-set titles (unchanged).", given), sessions.ToneSaid)
		}
	}
	if len(due) == 0 {
		return &sessions.Unneeded{Text: "All generated titles for skill-opened sessions already match the user request."}
	}
	for _, d := range due {
		progress(fmt.Sprintf(`  %s: "%s" -> "%s".`, d.session.ID, d.session.Title, d.title), sessions.ToneSaid)
	}
	if r.GetDryRun() {
		progress(fmt.Sprintf("Dry run: would retitle %s. Run without dry run to apply.", strs.Count(len(due), "session")),
			sessions.ToneGood)
		return nil
	}
	retitled := 0
	for _, d := range due {
		stored, skipped, err := s.retitle(ctx, d.session, d.title)
		if err != nil {
			return err
		}
		if skipped != "" {
			progress(fmt.Sprintf(`  %s skipped "%s": %s.`, d.session.ID, d.session.Title, skipped), sessions.ToneWarn)
			continue
		}
		if stored != d.title {
			progress(fmt.Sprintf(`  %s titled "%s" because another session uses "%s".`, d.session.ID, stored, d.title), sessions.ToneSaid)
		}
		retitled++
	}
	tone := sessions.ToneGood
	if retitled < len(due) {
		tone = sessions.ToneWarn
	}
	progress(fmt.Sprintf("Retitled %d of %s.", retitled, strs.Count(len(due), "session")), tone)
	return nil
}

// retitle atomically updates a session's title as derived, returning the stored title or the reason it was skipped.
func (s *store) retitle(ctx context.Context, found sessions.SkillTitled, derived string) (string, string, error) {
	var stored, kept, freed string
	err := s.write(ctx, func(tx *sql.Tx) error {
		stored, kept, freed = "", "", ""
		title := derived
		var current, source sql.NullString
		var profile string
		var hidden bool
		err := tx.QueryRowContext(ctx, `SELECT title, title_source, profile, hidden <> 0 FROM sessions WHERE id = ?`, found.ID).
			Scan(&current, &source, &profile, &hidden)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			kept = "the session was deleted"
			return nil
		case err != nil:
			return err
		case current.String != found.Title || sourceOf(source) == sessions.TitleUser:
			kept = "its title changed"
			return nil
		case current.String == sessions.BotChat && hidden:
			kept = "a bot relies on that title"
			return nil
		}
		if err := s.check(ctx, tx, found.ID, false); err != nil {
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				kept = "another icebath process owns it"
				return nil
			}
			return err
		}
		holder, err := titleHolderOf(ctx, tx, found.ID, title)
		if err != nil {
			return err
		}
		if holder != "" {
			err := s.freeTitle(ctx, tx, found.ID, holder, title)
			_, conflict := errors.AsType[*sessions.TitleConflict](err)
			_, elsewhere := errors.AsType[*sessions.Elsewhere](err)
			switch {
			case conflict || elsewhere:
				// Keep the existing holder's title and pick the next available numbered variant.
				next, err := nextTitle(ctx, tx, profile, title)
				if err != nil {
					return err
				}
				if title, err = sessions.SanitizeTitle(next); err != nil {
					kept = "another session uses the title and the numbered variant is too long"
					return nil
				}
			case err != nil:
				return err
			default:
				freed = holder
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ?`, title, sessions.TitleDerived,
			found.ID); err != nil {
			return err
		}
		stored = title
		return nil
	})
	if err != nil {
		return "", "", err
	}
	if stored != "" {
		if freed != "" {
			s.changed(found.ID, freed)
		} else {
			s.changed(found.ID)
		}
	}
	return stored, kept, nil
}
