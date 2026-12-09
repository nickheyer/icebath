package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The reads beside the plain listing that find sessions by what they hold: the working folders sessions recorded, with how many recorded
// each and the newest time one of them ended or started, and the titled sessions whose conversation opened with a skill expanded into the
// turn, which the retitle_skills task titles again from what the user typed (upstream conversation/_store/portability.py)

// endStamp is the SQL expression for the time a session row last counts at: its end, or its start when it did not end, each only inside
// the trust window, so an end outside the window reads as no end, and -1 when neither time is trusted
var endStamp = `CASE WHEN ` + trusted("ended_at") + ` THEN ended_at WHEN ` + trusted("started_at") + ` THEN started_at ELSE -1 END`

func (s *store) Folders(ctx context.Context, profile string, archived bool) ([]sessions.Folder, error) {
	// Every session counts, children, branches, continuations and hidden ones too, as a session that worked in a folder is a sign of work
	// there. A folder of spaces alone is no folder, and any other text, a tab included, is kept as the sessions keep it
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
		rows, err := db.QueryContext(ctx, `SELECT cwd, COUNT(*), MAX(`+endStamp+`) FROM sessions`+whereSQL(where)+` GROUP BY cwd ORDER BY cwd`,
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

// openingSQL is the SQL expression, over the session row under the alias s, for the id of the first message the user sent in the
// conversation of the row: the first user row with text, by time and then id, of the conversation's first session, in any state, and never
// a row only the model reads, so a summary written for the model never stands for what the user sent. A continuation therefore reads the
// message its conversation opened with
const openingSQL = `(SELECT f.id FROM messages f WHERE f.session_id = COALESCE(NULLIF(s.conversation_id, ''), s.id) AND f.role = 'user'
	AND f.content IS NOT NULL AND f.model_only = 0 ORDER BY f.timestamp, f.id LIMIT 1)`

func (s *store) SkillTitled(ctx context.Context, profile string, limit int) ([]sessions.SkillTitled, error) {
	// The first message starts with the lead text of a skill turn exactly, as sessions.DescribeSkill reads it, case included
	where := []string{`COALESCE(s.title, '') <> ''`, `(substr(m.content, 1, ?) = ? OR substr(m.content, 1, ?) = ?)`}
	args := []any{utf8.RuneCountInString(sessions.SkillPrefix), sessions.SkillPrefix, utf8.RuneCountInString(sessions.AutoSkillPrefix),
		sessions.AutoSkillPrefix}
	if profile != "" {
		where, args = append(where, `s.profile = ?`), append(args, profile)
	}
	// The limit is the statement's own, so 0 lists none and a negative limit every one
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

// sourceOf returns the source of a stored title in the vocabulary, ranked as titleRank ranks it: no source as a user title, and a source
// outside the vocabulary as a derived one
func sourceOf(stored sql.NullString) string {
	switch titleRank(stored) {
	case sessions.TitleRank(sessions.TitleUser):
		return sessions.TitleUser
	case sessions.TitleRank(sessions.TitleLLM):
		return sessions.TitleLLM
	}
	return sessions.TitleDerived
}

// skillTitle returns the title the instant titler gives the first message of a skill turn, as a session keeps a title: the title
// sessions.DeriveTitle makes from the skill's command and the request typed with it. It is empty when the message names neither, or when
// no title can be made from them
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

// reflects reports whether the stored title already is the title, or the title with the number a session takes while another session
// holds the title itself, so a session that took a number keeps it
func reflects(stored, title string) bool {
	if stored == title {
		return true
	}
	base, _, ok := sessions.NumberedTitle(stored)
	return ok && base == title
}

// retitling is a session the retitle_skills task titles again, with the title it takes
type retitling struct {
	session sessions.SkillTitled
	title   string
}

// retitleSkills titles again each titled session of the request's profile, or of every profile when it is empty, whose conversation
// opened with a skill expanded into the turn and whose title icebath made: the session takes the title the instant titler gives what the
// user typed, the skill's command and its request, as a derived title. A title the user gave is never touched, and a title that already
// is that title, or that title numbered, stays. A dry run only lists what would change (upstream hermes_cli/sessions_cmd.py
// _cmd_retitle_skills over portability.list_skill_scaffolded_sessions)
func (s *store) retitleSkills(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	// The titles come from the messages alone, so every such session is read, never only the newest ones
	found, err := s.SkillTitled(ctx, r.GetProfile(), -1)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &sessions.Unneeded{Text: "No titled session opened with a skill, so no title needs making again."}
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
		return &sessions.Unneeded{Text: "Each titled session that opened with a skill has a title the user gave, so no title needs making again."}
	}
	progress(strs.Count(len(found), "titled session")+" opened with a skill.", sessions.ToneSaid)
	if given > 0 {
		progress(fmt.Sprintf("  %s a title the user gave, which stays.", haveOf(given)), sessions.ToneSaid)
	}
	if len(due) == 0 {
		return &sessions.Unneeded{Text: "Each title icebath made for a session that opened with a skill already says what the user asked."}
	}
	for _, d := range due {
		progress(fmt.Sprintf(`  %s: "%s" becomes "%s".`, d.session.ID, d.session.Title, d.title), sessions.ToneSaid)
	}
	if r.GetDryRun() {
		progress(fmt.Sprintf("Would title %s again. Run the task without a dry run to write the titles.", strs.Count(len(due), "session")),
			sessions.ToneGood)
		return nil
	}
	retitled := 0
	for _, d := range due {
		stored, kept, err := s.retitle(ctx, d.session, d.title)
		if err != nil {
			return err
		}
		if kept != "" {
			progress(fmt.Sprintf(`  %s keeps "%s", because %s.`, d.session.ID, d.session.Title, kept), sessions.ToneWarn)
			continue
		}
		if stored != d.title {
			progress(fmt.Sprintf(`  %s is titled "%s", because another session holds "%s".`, d.session.ID, stored, d.title), sessions.ToneSaid)
		}
		retitled++
	}
	tone := sessions.ToneGood
	if retitled < len(due) {
		tone = sessions.ToneWarn
	}
	progress(fmt.Sprintf("Titled %d of %s again.", retitled, strs.Count(len(due), "session")), tone)
	return nil
}

// haveOf says how many of the sessions have something: 1 of them has, 2 of them have
func haveOf(n int) string {
	if n == 1 {
		return "1 of them has"
	}
	return fmt.Sprintf("%d of them have", n)
}

// retitle writes the title over the title of the session as a derived title, in one write, and returns the title it stored, or why the
// session kept its title: the session was deleted, its title or its title's source changed since the list read it so that it is no
// longer the title the list read or is a title the user gave, it is a bot's hidden Bot Session, which the bot finds by its title, or
// another live icebath runs it. Another session that holds the title gives the title up as freeTitle says, and when it does not, the
// session takes the next free number of the title, as the titler does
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
			kept = "it was deleted after the check"
			return nil
		case err != nil:
			return err
		case current.String != found.Title || sourceOf(source) == sessions.TitleUser:
			kept = "its title changed after the check"
			return nil
		case current.String == sessions.BotChat && hidden:
			kept = "a bot finds its session by that title"
			return nil
		}
		if err := s.check(ctx, tx, found.ID, false); err != nil {
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				kept = "another icebath runs it"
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
				// The holder keeps the title, so the session takes the title numbered past every number in use, which no session holds
				next, err := nextTitle(ctx, tx, profile, title)
				if err != nil {
					return err
				}
				if title, err = sessions.SanitizeTitle(next); err != nil {
					kept = "another session holds the title, and the title with a number is too long"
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
