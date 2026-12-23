package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// namespace returns the chat session-key prefix for a profile.
func namespace(name string) string {
	return sessions.ChatNamespace(name)
}

// purgeIdentity removes chat routes, hygiene state, declared API conversations, topics, and abandons pending delivery obligations for a deleted profile.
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
	// Mark undelivered obligations abandoned rather than deleting them so retention cleans them up and no sweep claims them.
	if _, err := tx.ExecContext(ctx, `UPDATE delivery_obligations SET state = 'abandoned', `+obligStamp+` WHERE (profile = ? OR
		substr(session_key, 1, ?) = ?) AND state NOT IN ('delivered', 'abandoned')`, now(), name, len(ns), ns); err != nil {
		return err
	}
	return purgeTopics(ctx, tx, name)
}

// rekeyed replaces the oldNS prefix with newNS when present.
func rekeyed(key, oldNS, newNS string) string {
	if rest, ok := strings.CutPrefix(key, oldNS); ok {
		return newNS + rest
	}
	return key
}

// rekeyJSON updates profile and session_key fields inside a JSON object, returning text unchanged if not a JSON object.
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

// Rekey renames a profile across sessions, routes, API conversations, chat topics, delivery obligations, and receipts.
// Returns an error if the target profile is busy or has colliding titles, routes, conversations, or topics.
func (s *store) Rekey(ctx context.Context, old, renamed string) error {
	if old == renamed {
		return nil
	}
	err := s.write(ctx, func(tx *sql.Tx) error { return s.rekey(ctx, tx, old, renamed) })
	if err == nil {
		s.changed()
	}
	return s.failed(err)
}

// errRehearsed rolls back Movable's dry-run transaction after confirming a rename would succeed.
var errRehearsed = errors.New("rehearsed")

// Movable reports why Rekey would refuse to rename profile old to renamed right now, or nil. It runs the rename itself in a
// transaction and rolls it back, so it gives exactly the verdict Rekey would (a session owned by another process, queued or running
// work or work without a known outcome, a live lock or lease, a title, route, conversation or topic both profiles have) and changes
// nothing, the expired locks the checks prune included. A profile's folder is renamed only after this passes: refusing afterwards
// would leave the rows under a profile name that no longer exists.
func (s *store) Movable(ctx context.Context, old, renamed string) error {
	if old == renamed {
		return nil
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.rekey(ctx, tx, old, renamed); err != nil {
			return err
		}
		return errRehearsed
	})
	if errors.Is(err, errRehearsed) {
		return nil
	}
	return s.failed(err)
}

// rekey is Rekey's change inside its transaction.
func (s *store) rekey(ctx context.Context, tx *sql.Tx, old, renamed string) error {
	oldNS, newNS := namespace(old), namespace(renamed)
	{
		// Reject rename if another live process owns any session in the profile or if any session has active work, locks, or leases.
		if err := s.checkProfile(ctx, tx, old); err != nil {
			return err
		}
		profileRows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE profile = ?`, old)
		if err != nil {
			return err
		}
		profileIDs, err := collect(profileRows)
		if err != nil {
			return err
		}
		if err := s.requireIdle(ctx, tx, profileIDs...); err != nil {
			return err
		}
		var title string
		err = tx.QueryRowContext(ctx, `SELECT a.title FROM sessions a JOIN sessions b ON b.profile = ? AND b.title = a.title WHERE a.profile = ? AND
			a.title IS NOT NULL LIMIT 1`, renamed, old).Scan(&title)
		if err == nil {
			return fmt.Errorf("profile %s already has a session titled %q, colliding with %s", renamed, title, old)
		}
		if err != sql.ErrNoRows {
			return err
		}
		var scope, target string
		err = tx.QueryRowContext(ctx, `SELECT a.scope, ? || substr(a.session_key, ?) FROM gateway_routing a JOIN gateway_routing b ON b.scope = a.scope
			AND b.session_key = ? || substr(a.session_key, ?) WHERE substr(a.session_key, 1, ?) = ? LIMIT 1`,
			newNS, len(oldNS)+1, newNS, len(oldNS)+1, len(oldNS), oldNS).Scan(&scope, &target)
		if err == nil {
			return fmt.Errorf("both profiles have route %q in scope %q", target, scope)
		}
		if err != sql.ErrNoRows {
			return err
		}
		// Reject rename if any declared API conversation key collides with the target namespace.
		var declared string
		err = tx.QueryRowContext(ctx, `SELECT ? || substr(a.declared_key, ?) FROM api_conversations a JOIN api_conversations b
			ON b.declared_key = ? || substr(a.declared_key, ?) WHERE substr(a.declared_key, 1, ?) = ? LIMIT 1`,
			newNS, len(oldNS)+1, newNS, len(oldNS)+1, len(oldNS), oldNS).Scan(&declared)
		if err == nil {
			return fmt.Errorf("both profiles have declared conversation %q", declared)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
			return err
		}
		if err := moveSubagents(ctx, tx, old, renamed); err != nil {
			return err
		}
		if _, err := moveDelegations(ctx, tx, old, renamed); err != nil {
			return err
		}
		// Rebase working directories and repository roots that reside inside the old profile directory.
		oldDir, newDir := s.config.ProfileDir(old), s.config.ProfileDir(renamed)
		width := utf8.RuneCountInString(oldDir)
		for _, column := range []string{"cwd", "git_repo_root"} {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE sessions SET %[1]s = ? || substr(%[1]s, ?) WHERE profile = ? AND (%[1]s = ? OR
				substr(%[1]s, 1, ?) = ?)`, column), newDir, width+1, renamed, oldDir, width+1, oldDir+string(filepath.Separator)); err != nil {
				return err
			}
		}
		// Update cross-profile sessions with session_key starting with oldNS after verifying none are live.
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
		if err := s.requireIdle(ctx, tx, keyed...); err != nil {
			return err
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
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_obligations SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
			return err
		}
		if err := rekeyTopics(ctx, tx, old, renamed); err != nil {
			return err
		}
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
			// Verify ownership and idle state before updating origin_json on sessions outside the renamed profile.
			if err := s.check(ctx, tx, id, false); err != nil {
				return err
			}
			if err := s.requireIdle(ctx, tx, id); err != nil {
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
	}
}

// failed wraps profile purge or rename errors with StoreError.
func (s *store) failed(err error) error {
	if err == nil {
		return nil
	}
	return &profile.StoreError{Store: s.currentPath(), Err: err}
}
