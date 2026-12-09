package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Start of the session keys of a profile's chats, as every session store has it
func namespace(name string) string {
	return sessions.ChatNamespace(name)
}

// Removes what the chat apps keep of a profile's chats: its routes, the failures of their cleanup, the conversations the API declared in
// its namespace and its chat topics, and abandons the final replies it still owes
func purgeIdentity(ctx context.Context, tx *sql.Tx, name string) error {
	ns := namespace(name)
	for _, statement := range []string{
		`DELETE FROM gateway_routing WHERE substr(session_key, 1, ?) = ?`,
		`DELETE FROM gateway_hygiene_state WHERE substr(session_key, 1, ?) = ?`,
		`DELETE FROM api_conversations WHERE substr(declared_key, 1, ?) = ?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, len(ns), ns); err != nil {
			return err
		}
	}
	// A final reply the profile still owes, by its profile or by the namespace of its chat key, is abandoned and never deleted, so no sweep
	// claims it for a bot that is gone and the ledger's own retention prunes it. A delivered reply stays as it was
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_obligations SET state = 'abandoned', `+obligStamp+` WHERE (profile = ? OR
		substr(session_key, 1, ?) = ?) AND state NOT IN ('delivered', 'abandoned')`, now(), name, len(ns), ns); err != nil {
		return err
	}
	// The chats the profile kept for commands and the topics bound under its name or in its namespace go
	return purgeTopics(ctx, tx, name)
}

// Key with the namespace of the old profile changed to the new one's, the same key when it lies in no such namespace
func rekeyed(key, oldNS, newNS string) string {
	if rest, ok := strings.CutPrefix(key, oldNS); ok {
		return newNS + rest
	}
	return key
}

// JSON object with its profile and session key moved to the new profile, as it was when it is no object
func rekeyJSON(text, old, renamed, oldNS, newNS string) string {
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return text
	}
	if doc["profile"] == old {
		doc["profile"] = renamed
	}
	if key, ok := doc["session_key"].(string); ok {
		doc["session_key"] = rekeyed(key, oldNS, newNS)
	}
	if origin, ok := doc["origin"].(map[string]any); ok && origin["profile"] == old {
		origin["profile"] = renamed
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return text
	}
	return string(data)
}

// Moves every session of a profile, the keys of its chats, its routes, its declared conversation keys, its chat topics, the final replies
// it owes and the receipts that name them to its new name, at once. Refused when the new name already holds a session title, a route, a
// declared conversation key or a chat topic the move would collide with
func (s *store) Rekey(ctx context.Context, old, renamed string) error {
	if old == renamed {
		return nil
	}
	oldNS, newNS := namespace(old), namespace(renamed)
	err := s.write(ctx, func(tx *sql.Tx) error {
		// No session another live process runs is moved from under it
		if err := s.checkProfile(ctx, tx, old); err != nil {
			return err
		}
		var title string
		err := tx.QueryRowContext(ctx, `SELECT a.title FROM sessions a JOIN sessions b ON b.profile = ? AND b.title = a.title WHERE a.profile = ? AND
			a.title IS NOT NULL LIMIT 1`, renamed, old).Scan(&title)
		if err == nil {
			return fmt.Errorf("the profile %s already has a session titled %q, the same as one of %s", renamed, title, old)
		}
		if err != sql.ErrNoRows {
			return err
		}
		var scope, target string
		err = tx.QueryRowContext(ctx, `SELECT a.scope, ? || substr(a.session_key, ?) FROM gateway_routing a JOIN gateway_routing b ON b.scope = a.scope
			AND b.session_key = ? || substr(a.session_key, ?) WHERE substr(a.session_key, 1, ?) = ? LIMIT 1`,
			newNS, len(oldNS)+1, newNS, len(oldNS)+1, len(oldNS), oldNS).Scan(&scope, &target)
		if err == nil {
			return fmt.Errorf("both profiles hold the route %q in %q", target, scope)
		}
		if err != sql.ErrNoRows {
			return err
		}
		// The API registers the conversations its clients declare in the chat namespace of the profile, so they move with it, and a key the
		// new name holds already refuses the move before anything changes
		var declared string
		err = tx.QueryRowContext(ctx, `SELECT ? || substr(a.declared_key, ?) FROM api_conversations a JOIN api_conversations b
			ON b.declared_key = ? || substr(a.declared_key, ?) WHERE substr(a.declared_key, 1, ?) = ? LIMIT 1`,
			newNS, len(oldNS)+1, newNS, len(oldNS)+1, len(oldNS), oldNS).Scan(&declared)
		if err == nil {
			return fmt.Errorf("both profiles hold the declared conversation %q", declared)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
			return err
		}
		// The subagent records move to the new name with the sessions, as upstream's move them with the profile folder
		if err := moveSubagents(ctx, tx, old, renamed); err != nil {
			return err
		}
		// The delegation ledger rows move to the new name with them
		if _, err := moveDelegations(ctx, tx, old, renamed); err != nil {
			return err
		}
		// Folders the sessions worked in that lay in the profile's folder are in its new one now
		oldDir, newDir := s.config.ProfileDir(old), s.config.ProfileDir(renamed)
		width := utf8.RuneCountInString(oldDir)
		for _, column := range []string{"cwd", "git_repo_root"} {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE sessions SET %[1]s = ? || substr(%[1]s, ?) WHERE profile = ? AND (%[1]s = ? OR
				substr(%[1]s, 1, ?) = ?)`, column), newDir, width+1, renamed, oldDir, width+1, oldDir+string(filepath.Separator)); err != nil {
				return err
			}
		}
		// A session of another profile whose chat key lies in this profile's namespace, a crossing that the doctor reports, has its key
		// changed too: none another live process runs is changed under it
		elsewhere, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE profile <> ? AND substr(session_key, 1, ?) = ?`, renamed, len(oldNS), oldNS)
		if err != nil {
			return err
		}
		keyed, err := collect(elsewhere)
		if err != nil {
			return err
		}
		for _, id := range keyed {
			if err := s.check(ctx, tx, id, false); err != nil {
				return err
			}
		}
		for _, statement := range []string{
			`UPDATE sessions SET session_key = ? || substr(session_key, ?) WHERE substr(session_key, 1, ?) = ?`,
			`UPDATE gateway_hygiene_state SET session_key = ? || substr(session_key, ?) WHERE substr(session_key, 1, ?) = ?`,
			`UPDATE api_conversations SET declared_key = ? || substr(declared_key, ?) WHERE substr(declared_key, 1, ?) = ?`,
			`UPDATE delivery_obligations SET session_key = ? || substr(session_key, ?) WHERE substr(session_key, 1, ?) = ?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, newNS, len(oldNS)+1, len(oldNS), oldNS); err != nil {
				return err
			}
		}
		// The final replies owed to the profile's chats are sent through its new name
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_obligations SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
			return err
		}
		// The chats kept for commands and the topics bound to sessions move with the profile, and a chat or topic the new name keeps
		// already refuses the rename
		if err := rekeyTopics(ctx, tx, old, renamed); err != nil {
			return err
		}
		// The receipts of the conversations keep naming the routes, the routing entries and the declared keys that moved
		if err := moveReceipts(ctx, tx, old, renamed); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, origin_json FROM sessions WHERE origin_json IS NOT NULL AND origin_json LIKE '%"profile"%'`)
		if err != nil {
			return err
		}
		origins := map[string]string{}
		for rows.Next() {
			var id, origin string
			if err := rows.Scan(&id, &origin); err != nil {
				rows.Close()
				return err
			}
			if changed := rekeyJSON(origin, old, renamed, oldNS, newNS); changed != origin {
				origins[id] = changed
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for id, origin := range origins {
			// A session of another profile whose chat names this one is checked too: none another live process runs is changed under it
			if err := s.check(ctx, tx, id, false); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET origin_json = ? WHERE id = ?`, origin, id); err != nil {
				return err
			}
		}
		rows, err = tx.QueryContext(ctx, `SELECT scope, session_key, entry_json FROM gateway_routing WHERE substr(session_key, 1, ?) = ?`, len(oldNS), oldNS)
		if err != nil {
			return err
		}
		type route struct{ scope, key, entry string }
		var routes []route
		for rows.Next() {
			var r route
			if err := rows.Scan(&r.scope, &r.key, &r.entry); err != nil {
				rows.Close()
				return err
			}
			routes = append(routes, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range routes {
			if _, err := tx.ExecContext(ctx, `UPDATE gateway_routing SET session_key = ?, entry_json = ? WHERE scope = ? AND session_key = ?`,
				rekeyed(r.key, oldNS, newNS), rekeyJSON(r.entry, old, renamed, oldNS, newNS), r.scope, r.key); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.changed()
	}
	return s.failed(err)
}

// Failure of a profile's purge or move naming the database it failed on
func (s *store) failed(err error) error {
	if err == nil {
		return nil
	}
	return &profile.StoreError{Store: s.path, Err: err}
}
