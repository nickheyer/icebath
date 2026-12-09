package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// declaredTable finds the name of each table a schema fragment makes
var declaredTable = regexp.MustCompile(`(?i)CREATE\s+TABLE\s+IF\s+NOT\s+EXISTS\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(`)

// declaredTables returns, in lower case, the name of every table the schema fragments of the session database make, read once
var declaredTables = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, ddl := range tableFragments {
		for _, found := range declaredTable.FindAllStringSubmatch(ddl, -1) {
			out[strings.ToLower(found[1])] = true
		}
	}
	return out
})

// topicTableNames returns the tables of modes and bindings that the schema declares for the chat app, the app name followed by
// _topic_modes and _topic_bindings, and false when it declares no such pair. Only a declared name ever reaches a statement
func topicTableNames(platform string) (modes, bindings string, ok bool) {
	if platform == "" {
		return "", "", false
	}
	modes, bindings = strings.ToLower(platform)+"_topic_modes", strings.ToLower(platform)+"_topic_bindings"
	tables := declaredTables()
	return modes, bindings, tables[modes] && tables[bindings]
}

// topicPairs returns the tables of modes and bindings of every chat app whose pair the schema declares, sorted by the app
func topicPairs() [][2]string {
	var out [][2]string
	for _, name := range slices.Sorted(maps.Keys(declaredTables())) {
		if app, ok := strings.CutSuffix(name, "_topic_modes"); ok {
			if modes, bindings, declared := topicTableNames(app); declared {
				out = append(out, [2]string{modes, bindings})
			}
		}
	}
	return out
}

// rekeyTopics moves the topic rows of a renamed profile to its new name inside the caller's write, as upstream's profile rename moves
// them: the mode of each chat and the binding of each topic take the new profile, and the session key of each binding takes the new
// profile's chat namespace. A chat or a topic that the new name keeps already refuses the rename, and the caller's write then changes
// nothing
func rekeyTopics(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	oldNS, newNS := namespace(old), namespace(renamed)
	for _, pair := range topicPairs() {
		modes, bindings := pair[0], pair[1]
		var chat, thread string
		err := tx.QueryRowContext(ctx, `SELECT a.chat_id FROM `+modes+` a JOIN `+modes+` b ON b.profile = ? AND b.chat_id = a.chat_id
			WHERE a.profile = ? LIMIT 1`, renamed, old).Scan(&chat)
		if err == nil {
			return fmt.Errorf("both profiles keep topics for the chat %q", chat)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT a.chat_id, a.thread_id FROM `+bindings+` a JOIN `+bindings+` b ON b.profile = ? AND
			b.chat_id = a.chat_id AND b.thread_id = a.thread_id WHERE a.profile = ? LIMIT 1`, renamed, old).Scan(&chat, &thread)
		if err == nil {
			return fmt.Errorf("both profiles bind the topic %q of the chat %q", thread, chat)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, statement := range []string{`UPDATE ` + modes + ` SET profile = ? WHERE profile = ?`,
			`UPDATE ` + bindings + ` SET profile = ? WHERE profile = ?`} {
			if _, err := tx.ExecContext(ctx, statement, renamed, old); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE `+bindings+` SET session_key = ? || substr(session_key, ?) WHERE substr(session_key, 1, ?) = ?`,
			newNS, len(oldNS)+1, len(oldNS), oldNS); err != nil {
			return err
		}
	}
	return nil
}

// purgeTopics deletes the topic rows of a removed profile inside the caller's write, as upstream's profile purge deletes them: the mode
// of each of its chats, and each binding kept under its name or whose session key lies in its chat namespace. A binding of a session the
// purge deletes goes with the session row anyway
func purgeTopics(ctx context.Context, tx *sql.Tx, name string) error {
	ns := namespace(name)
	for _, pair := range topicPairs() {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+pair[0]+` WHERE profile = ?`, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+pair[1]+` WHERE profile = ? OR substr(session_key, 1, ?) = ?`, name, len(ns),
			ns); err != nil {
			return err
		}
	}
	return nil
}

// topicTables is the topic store of one chat app: its pair of declared tables, read and written through the routing facet
type topicTables struct {
	r               routing
	modes, bindings string
}

// Topics returns the topic store of the chat app, and false when the schema declares no topic tables for it.
func (r routing) Topics(platform string) (sessions.TopicStore, bool) {
	modes, bindings, ok := topicTableNames(platform)
	if !ok {
		return nil, false
	}
	return topicTables{r: r, modes: modes, bindings: bindings}, true
}

// optionalBool returns the flag as SQLite keeps it: 1 or 0, and NULL for a flag nobody checked
func optionalBool(flag *bool) any {
	if flag == nil {
		return nil
	}
	return boolInt(*flag)
}

// EnableTopics upserts the mode of the chat: on, kept by the user who turned it on, with the capability flags as given, NULL for a flag
// nobody checked, and the time of this enable as the time the capability was checked. The first time topics were turned on stays.
func (t topicTables) EnableTopics(ctx context.Context, profile, chat, user string, topics, userTopics *bool) error {
	profile = sessions.TopicProfile(profile)
	at := now()
	return t.r.s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO `+t.modes+` (profile, chat_id, user_id, enabled, activated_at, updated_at, topics_enabled,
			users_create_topics, checked_at) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?)
			ON CONFLICT (profile, chat_id) DO UPDATE SET user_id = excluded.user_id, enabled = 1, updated_at = excluded.updated_at,
			topics_enabled = excluded.topics_enabled, users_create_topics = excluded.users_create_topics, checked_at = excluded.checked_at`,
			profile, chat, user, at, at, optionalBool(topics), optionalBool(userTopics), at)
		return err
	})
}

// DisableTopics turns the mode of the chat off and, with clear, deletes the bindings of the chat in the profile, in one write. A chat with
// no mode row keeps none.
func (t topicTables) DisableTopics(ctx context.Context, profile, chat string, clear bool) error {
	profile = sessions.TopicProfile(profile)
	return t.r.s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE `+t.modes+` SET enabled = 0, updated_at = ? WHERE profile = ? AND chat_id = ?`, now(), profile,
			chat); err != nil || !clear {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM `+t.bindings+` WHERE profile = ? AND chat_id = ?`, profile, chat)
		return err
	})
}

// DeleteTopic deletes the binding of the topic and, when that was the last binding of the chat in the profile, turns the mode of the chat
// off in the same write, so a person who turned topics off in the app without /topic off is no longer sent into a topic.
func (t topicTables) DeleteTopic(ctx context.Context, profile, chat, thread string) (int, error) {
	profile = sessions.TopicProfile(profile)
	var deleted int64
	err := t.r.s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM `+t.bindings+` WHERE profile = ? AND chat_id = ? AND thread_id = ?`, profile, chat, thread)
		if err != nil {
			return err
		}
		if deleted, err = result.RowsAffected(); err != nil || deleted == 0 {
			return err
		}
		var left int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t.bindings+` WHERE profile = ? AND chat_id = ?`, profile, chat).Scan(&left); err != nil {
			return err
		}
		if left > 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+t.modes+` SET enabled = 0, updated_at = ? WHERE profile = ? AND chat_id = ?`, now(), profile, chat)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(deleted), nil
}

// BindTopic binds the topic in one write that reads everything it decides on again: the compare and swap of an expected session first,
// then the binding the session holds elsewhere, which refuses the bind or, for a move within the profile, goes, then the session row, and
// last the upsert of the topic, which keeps the first link time.
func (t topicTables) BindTopic(ctx context.Context, bind sessions.TopicBind) (bool, error) {
	profile := sessions.TopicProfile(bind.Profile)
	mode := bind.Mode
	if mode == "" {
		mode = sessions.TopicAuto
	}
	bound := false
	err := t.r.s.write(ctx, func(tx *sql.Tx) error {
		bound = false
		if bind.Expected != "" {
			var current string
			err := tx.QueryRowContext(ctx, `SELECT session_id FROM `+t.bindings+` WHERE profile = ? AND chat_id = ? AND thread_id = ?`, profile,
				bind.Chat, bind.Thread).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if current != bind.Expected {
				return nil
			}
		}
		var heldProfile, heldChat, heldThread string
		err := tx.QueryRowContext(ctx, `SELECT profile, chat_id, thread_id FROM `+t.bindings+` WHERE session_id = ?`, bind.Session).
			Scan(&heldProfile, &heldChat, &heldThread)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case heldProfile == profile && heldChat == bind.Chat && heldThread == bind.Thread:
		case !bind.Move || heldProfile != profile:
			return &sessions.TopicLinked{Session: bind.Session}
		default:
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+t.bindings+` WHERE session_id = ?`, bind.Session); err != nil {
				return err
			}
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, bind.Session).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return sessions.ErrNotFound
		}
		at := now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+t.bindings+` (profile, chat_id, thread_id, user_id, session_key, session_id, managed_mode,
			linked_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (profile, chat_id, thread_id) DO UPDATE SET user_id = excluded.user_id, session_key = excluded.session_key,
			session_id = excluded.session_id, managed_mode = excluded.managed_mode, updated_at = excluded.updated_at`,
			profile, bind.Chat, bind.Thread, bind.User, bind.Key, bind.Session, mode, at, at); err != nil {
			return err
		}
		bound = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return bound, nil
}

// TopicsOn reads, in one read, whether the mode row of the chat in the profile names the user and is on.
func (t topicTables) TopicsOn(ctx context.Context, profile, chat, user string) (bool, error) {
	db, done, err := t.r.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var enabled int
	err = db.QueryRowContext(ctx, `SELECT enabled FROM `+t.modes+` WHERE profile = ? AND chat_id = ? AND user_id = ?`,
		sessions.TopicProfile(profile), chat, user).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return enabled != 0, err
}

// topicColumns are the columns of a binding in the order scanTopic reads them
const topicColumns = `profile, chat_id, thread_id, user_id, session_key, session_id, managed_mode, linked_at, updated_at`

// scanTopic reads one binding row
func scanTopic(row scanner) (sessions.TopicBinding, error) {
	var binding sessions.TopicBinding
	var linked, updated float64
	if err := row.Scan(&binding.Profile, &binding.Chat, &binding.Thread, &binding.User, &binding.Key, &binding.Session, &binding.Mode, &linked,
		&updated); err != nil {
		return sessions.TopicBinding{}, err
	}
	binding.Linked, binding.Updated = fromSeconds(linked), fromSeconds(updated)
	return binding, nil
}

// oneTopic reads, in one read, the binding the statement finds, or nil
func (t topicTables) oneTopic(ctx context.Context, where string, args ...any) (*sessions.TopicBinding, error) {
	db, done, err := t.r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	binding, err := scanTopic(db.QueryRowContext(ctx, `SELECT `+topicColumns+` FROM `+t.bindings+` WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &binding, nil
}

// Topic returns the binding of the topic in the profile, or nil.
func (t topicTables) Topic(ctx context.Context, profile, chat, thread string) (*sessions.TopicBinding, error) {
	return t.oneTopic(ctx, `profile = ? AND chat_id = ? AND thread_id = ?`, sessions.TopicProfile(profile), chat, thread)
}

// SessionTopic returns the binding of the session in any profile, or nil.
func (t topicTables) SessionTopic(ctx context.Context, session string) (*sessions.TopicBinding, error) {
	return t.oneTopic(ctx, `session_id = ?`, session)
}

// ChatTopics returns, in one read, the bindings of the chat in the profile, the most recently bound first, then the most recently linked
// and then by topic.
func (t topicTables) ChatTopics(ctx context.Context, profile, chat string) ([]sessions.TopicBinding, error) {
	db, done, err := t.r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT `+topicColumns+` FROM `+t.bindings+` WHERE profile = ? AND chat_id = ?
		ORDER BY updated_at DESC, linked_at DESC, thread_id`, sessions.TopicProfile(profile), chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.TopicBinding
	for rows.Next() {
		binding, err := scanTopic(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, binding)
	}
	return out, rows.Err()
}
