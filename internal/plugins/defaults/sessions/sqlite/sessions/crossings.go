package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Cross-profile detection and repair in the shared SQLite store.
// Crossings occur when a session's parent, incoming route, or session key belongs to a different profile.
// Repairs move sessions, routes, receipts, and hygiene streaks into the target profile namespace and sever cross-profile parent links.

// splitKey extracts the profile and remainder from an agent:<namespace>:<rest> key (reversing sessions.ChatNamespace).
// Returns false for keys outside profile namespaces.
func splitKey(key string) (string, string, bool) {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) < 3 || parts[0] != "agent" || parts[1] == "" {
		return "", "", false
	}
	switch parts[1] {
	case "main":
		return "default", parts[2], true
	case "main~":
		return "main", parts[2], true
	}
	return parts[1], parts[2], true
}

// KeyProfile returns the profile owning key's chat namespace, or false if key is not in a profile namespace.
func KeyProfile(key string) (string, bool) {
	owner, _, ok := splitKey(key)
	return owner, ok
}

// rehomed rewrites key into profile's chat namespace, or returns false if key is not in a profile namespace.
func rehomed(key, profile string) (string, bool) {
	owner, rest, ok := splitKey(key)
	switch {
	case !ok:
		return key, false
	case owner == profile:
		return key, true
	}
	return sessions.ChatNamespace(profile) + rest, true
}

// rehomeObject updates profile, session_key, and origin.profile fields in object to target profile, reporting whether anything changed.
func rehomeObject(object *jsonx.Object, profile string) bool {
	changed := false
	if named, ok := object.Value("profile").(string); ok && named != profile {
		object.Set("profile", profile)
		changed = true
	}
	if key, ok := object.Value("session_key").(string); ok {
		if moved, ok := rehomed(key, profile); ok && moved != key {
			object.Set("session_key", moved)
			changed = true
		}
	}
	if origin, ok := object.Value("origin").(*jsonx.Object); ok {
		if named, ok := origin.Value("profile").(string); ok && named != profile {
			origin.Set("profile", profile)
			changed = true
		}
	}
	return changed
}

// rehomedJSON applies rehomeObject to JSON text, returning false when unchanged or not a JSON object.
func rehomedJSON(text, profile string) (string, bool, error) {
	return restamped(text, func(object *jsonx.Object) bool { return rehomeObject(object, profile) })
}

// rehome migrates session keys, origins, routes, hygiene streaks, declared API keys, receipts, and topic bindings for moved sessions
// into profile. Existing target routes/declared keys win on collision, and cross-profile topic bindings are deleted.
func rehome(ctx context.Context, tx *sql.Tx, moved []string, profile string) error {
	if len(moved) == 0 {
		return nil
	}
	data, err := json.Marshal(moved)
	if err != nil {
		return err
	}
	listed := string(data)
	// renames maps old session keys to their new rehomed keys.
	renames := map[string]string{}
	if err := rehomeKeys(ctx, tx, listed, profile, renames); err != nil {
		return err
	}
	if err := rehomeRoutes(ctx, tx, listed, profile, renames); err != nil {
		return err
	}
	if err := rehomeStreaks(ctx, tx, renames); err != nil {
		return err
	}
	if err := rehomeDeclared(ctx, tx, listed, profile); err != nil {
		return err
	}
	if err := rehomeReceipts(ctx, tx, listed, profile); err != nil {
		return err
	}
	return dropTopics(ctx, tx, listed, profile)
}

// rehomeKeys updates session_key and origin_json for listed sessions and records renamed keys in renames.
func rehomeKeys(ctx context.Context, tx *sql.Tx, listed, profile string, renames map[string]string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(session_key, ''), COALESCE(origin_json, '') FROM sessions
		WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id`, listed)
	if err != nil {
		return err
	}
	type keyed struct{ id, key, origin string }
	var found []keyed
	for rows.Next() {
		var k keyed
		if err := rows.Scan(&k.id, &k.key, &k.origin); err != nil {
			rows.Close()
			return err
		}
		found = append(found, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, k := range found {
		key := k.key
		if moved, ok := rehomed(k.key, profile); ok && moved != k.key {
			key = moved
			renames[k.key] = moved
		}
		origin, changed := k.origin, false
		if k.origin != "" {
			if origin, changed, err = rehomedJSON(k.origin, profile); err != nil {
				return err
			}
		}
		if key == k.key && !changed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET session_key = NULLIF(?, ''), origin_json = NULLIF(?, '') WHERE id = ?`, key, origin,
			k.id); err != nil {
			return err
		}
	}
	return nil
}

// rehomeRoutes updates gateway_routing entries targeting listed sessions, dropping entries that collide with an existing target route.
func rehomeRoutes(ctx context.Context, tx *sql.Tx, listed, profile string, renames map[string]string) error {
	rows, err := tx.QueryContext(ctx, `SELECT scope, session_key, entry_json FROM gateway_routing WHERE `+routeNamed+`
		IN (SELECT value FROM json_each(?)) AND `+routeNamesText+` ORDER BY scope, session_key`, listed)
	if err != nil {
		return err
	}
	type route struct{ scope, key, entry string }
	var found []route
	for rows.Next() {
		var r route
		if err := rows.Scan(&r.scope, &r.key, &r.entry); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range found {
		key, ok := rehomed(r.key, profile)
		if !ok {
			continue
		}
		entry, changed, err := rehomedJSON(r.entry, profile)
		if err != nil {
			return err
		}
		if key == r.key {
			if changed {
				if _, err := tx.ExecContext(ctx, `UPDATE gateway_routing SET entry_json = ? WHERE scope = ? AND session_key = ?`, entry, r.scope,
					r.key); err != nil {
					return err
				}
			}
			continue
		}
		renames[r.key] = key
		var held int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM gateway_routing WHERE scope = ? AND session_key = ?`, r.scope, key).Scan(&held); {
		case err == nil:
			_, err = tx.ExecContext(ctx, `DELETE FROM gateway_routing WHERE scope = ? AND session_key = ?`, r.scope, r.key)
			if err != nil {
				return err
			}
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `UPDATE gateway_routing SET session_key = ?, entry_json = ? WHERE scope = ? AND session_key = ?`, key,
				entry, r.scope, r.key); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

// rehomeStreaks migrates gateway_hygiene_state failure streaks for keys no longer referenced by any route or session.
func rehomeStreaks(ctx context.Context, tx *sql.Tx, renames map[string]string) error {
	for _, old := range slices.Sorted(maps.Keys(renames)) {
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM gateway_routing WHERE session_key = ?1)
			OR EXISTS (SELECT 1 FROM sessions WHERE session_key = ?1)`, old).Scan(&held); err != nil {
			return err
		}
		if held {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_hygiene_state (session_key, failure_streak)
			SELECT ?, failure_streak FROM gateway_hygiene_state WHERE session_key = ? ON CONFLICT (session_key) DO NOTHING`, renames[old],
			old); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_hygiene_state WHERE session_key = ?`, old); err != nil {
			return err
		}
	}
	return nil
}

// rehomeDeclared migrates api_conversations declared keys for listed sessions, deleting collisions.
func rehomeDeclared(ctx context.Context, tx *sql.Tx, listed, profile string) error {
	rows, err := tx.QueryContext(ctx, `SELECT declared_key FROM api_conversations WHERE session_id IN (SELECT value FROM json_each(?))
		ORDER BY declared_key`, listed)
	if err != nil {
		return err
	}
	declared, err := collect(rows)
	if err != nil {
		return err
	}
	for _, old := range declared {
		key, ok := rehomed(old, profile)
		if !ok || key == old {
			continue
		}
		var held int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM api_conversations WHERE declared_key = ?`, key).Scan(&held); {
		case err == nil:
			if _, err := tx.ExecContext(ctx, `DELETE FROM api_conversations WHERE declared_key = ?`, old); err != nil {
				return err
			}
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `UPDATE api_conversations SET declared_key = ? WHERE declared_key = ?`, key, old); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

// rehomeReceipts updates api_bindings and session_receipts referencing listed sessions to point to profile.
// Local receipts preserve their own profile because their session ID is derived from it (authority.LocalID).
func rehomeReceipts(ctx context.Context, tx *sql.Tx, listed, profile string) error {
	rows, err := tx.QueryContext(ctx, `SELECT session_id, receipt_json FROM api_bindings WHERE session_id IN (SELECT value FROM json_each(?))
		ORDER BY session_id`, listed)
	if err != nil {
		return err
	}
	receipts := map[string]string{}
	for rows.Next() {
		var session, stored string
		if err := rows.Scan(&session, &stored); err != nil {
			rows.Close()
			return err
		}
		receipts[session] = stored
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, session := range slices.Sorted(maps.Keys(receipts)) {
		moved, changed, err := restamped(receipts[session], func(receipt *jsonx.Object) bool {
			changed := false
			if named, ok := receipt.Value("profile_id").(string); ok && named != profile {
				receipt.Set("profile_id", profile)
				changed = true
			}
			for _, field := range [...]string{"route", "declared_key"} {
				if key, ok := receipt.Value(field).(string); ok {
					if to, ok := rehomed(key, profile); ok && to != key {
						receipt.Set(field, to)
						changed = true
					}
				}
			}
			if entry, ok := receipt.Value("entry").(*jsonx.Object); ok && rehomeObject(entry, profile) {
				changed = true
			}
			return changed
		})
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_bindings SET receipt_json = ? WHERE session_id = ?`, moved, session); err != nil {
			return err
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT session_id, route, entry_json FROM session_receipts WHERE target_id IN (SELECT value FROM json_each(?))
		ORDER BY session_id`, listed)
	if err != nil {
		return err
	}
	type local struct{ session, route, entry string }
	var locals []local
	for rows.Next() {
		var l local
		if err := rows.Scan(&l.session, &l.route, &l.entry); err != nil {
			rows.Close()
			return err
		}
		locals = append(locals, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range locals {
		entry, changed, err := rehomedJSON(l.entry, profile)
		if err != nil {
			return err
		}
		route, _ := rehomed(l.route, profile)
		if !changed && route == l.route {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE session_receipts SET route = ?, entry_json = ? WHERE session_id = ?`, route, entry,
			l.session); err != nil {
			return err
		}
	}
	return nil
}

// dropTopics deletes topic bindings in other profiles pointing to listed sessions.
func dropTopics(ctx context.Context, tx *sql.Tx, listed, profile string) error {
	for _, table := range slices.Sorted(maps.Keys(declaredTables())) {
		if !strings.HasSuffix(table, "_topic_bindings") {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE session_id IN (SELECT value FROM json_each(?)) AND profile <> ?`, listed,
			sessions.TopicProfile(profile)); err != nil {
			return err
		}
	}
	return nil
}

// severCrossed detaches parent links left crossing profile boundaries after a move, returning the unparented session IDs.
func (s *store) severCrossed(ctx context.Context, tx *sql.Tx, moved []string) ([]string, error) {
	if len(moved) == 0 {
		return nil, nil
	}
	listed, err := json.Marshal(moved)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id
		WHERE c.id IN (SELECT value FROM json_each(?1)) AND c.profile <> p.profile
		UNION SELECT c.id FROM sessions p JOIN sessions c ON c.parent_session_id = p.id
		WHERE p.id IN (SELECT value FROM json_each(?1)) AND c.profile <> p.profile ORDER BY 1`, string(listed))
	if err != nil {
		return nil, err
	}
	cut, err := collect(rows)
	if err != nil {
		return nil, err
	}
	return cut, s.unparent(ctx, tx, cut)
}

// unparent clears parent_session_id and bumps runtime_revision for ids, failing if any session is owned by another live process.
func (s *store) unparent(ctx context.Context, tx *sql.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	for _, id := range ids {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET parent_session_id = NULL, runtime_revision = runtime_revision + 1
		WHERE id IN (SELECT value FROM json_each(?))`, string(listed))
	return err
}

// carried moves sidecar files for moved sessions before notifying watchers and OnOwning listeners.
func (s *store) carried(to map[string]map[string][]string, touched []string) {
	for _, target := range slices.Sorted(maps.Keys(to)) {
		for _, was := range slices.Sorted(maps.Keys(to[target])) {
			s.registry.Moved(s.config.In(was), s.config.In(target), to[target][was])
		}
	}
	s.changed(touched...)
	s.registry.Owning()
}

// wantedIDs returns sorted, deduplicated non-empty IDs.
func wantedIDs(ids []string) []string {
	out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	slices.Sort(out)
	return slices.Compact(out)
}

// absent reports whether the database file does not exist on disk.
func (a admin) absent() (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	return !fsx.IsFile(path), nil
}

// crossingTally counts message rows and checks ledger references for a crossing.
const crossingTally = `SELECT (SELECT COUNT(*) FROM messages WHERE session_id = ?1),
	EXISTS (SELECT 1 FROM admissions WHERE session_id = ?1) OR EXISTS (SELECT 1 FROM worker_executions WHERE session_id = ?1)`

// crossingRow selects session and parent fields for a Crossing record.
const crossingRow = `s.id, s.profile, COALESCE(s.session_key, ''), COALESCE(s.parent_session_id, ''), COALESCE(p.profile, '')`

// Crossed lists cross-profile parents, incoming routes, and mislabelled session keys in a single snapshot without creating the database.
func (a admin) Crossed(ctx context.Context) (sessions.Crossed, error) {
	var out sessions.Crossed
	if gone, err := a.absent(); err != nil || gone {
		return out, err
	}
	read := func(q querier) error {
		out = sessions.Crossed{}
		var err error
		if out.Parents, err = crossedParents(ctx, q); err != nil {
			return err
		}
		if out.Routed, err = crossedRoutes(ctx, q); err != nil {
			return err
		}
		out.Mislabelled, err = crossedKeys(ctx, q, out.Routed)
		return err
	}
	// Retry once if a concurrent write interrupted the snapshot read.
	for range 2 {
		held, err := a.s.snapshot(ctx, read)
		if err != nil {
			return sessions.Crossed{}, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// scanCrossing scans a crossingRow prefix followed by any extra destinations, populating KeyProfile.
func scanCrossing(row scanner, more ...any) (sessions.Crossing, error) {
	var c sessions.Crossing
	if err := row.Scan(append([]any{&c.Session, &c.Profile, &c.Key, &c.Parent, &c.ParentProfile}, more...)...); err != nil {
		return c, err
	}
	c.KeyProfile, _ = KeyProfile(c.Key)
	return c, nil
}

// tallied populates Messages and Ledgered counts for each crossing.
func tallied(ctx context.Context, q querier, list []sessions.Crossing) error {
	for i := range list {
		if err := q.QueryRowContext(ctx, crossingTally, list[i].Session).Scan(&list[i].Messages, &list[i].Ledgered); err != nil {
			return err
		}
	}
	return nil
}

// crossedParents lists sessions when their parent belongs to a different profile.
func crossedParents(ctx context.Context, q querier) ([]sessions.Crossing, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+crossingRow+` FROM sessions s JOIN sessions p ON p.id = s.parent_session_id
		WHERE s.profile <> p.profile ORDER BY s.started_at, s.id`)
	if err != nil {
		return nil, err
	}
	var out []sessions.Crossing
	for rows.Next() {
		c, err := scanCrossing(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tallied(ctx, q, out)
}

// crossedRoutes lists sessions targeted by gateway_routing keys in a different profile's namespace.
func crossedRoutes(ctx context.Context, q querier) ([]sessions.Crossing, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+crossingRow+`, gateway_routing.session_key FROM gateway_routing
		JOIN sessions s ON s.id = `+routeNamed+` LEFT JOIN sessions p ON p.id = s.parent_session_id
		WHERE `+routeNamesText+` AND substr(gateway_routing.session_key, 1, 6) = 'agent:'
		ORDER BY s.started_at, s.id, gateway_routing.session_key`)
	if err != nil {
		return nil, err
	}
	var out []sessions.Crossing
	seen := map[[2]string]bool{}
	for rows.Next() {
		var route string
		c, err := scanCrossing(rows, &route)
		if err != nil {
			rows.Close()
			return nil, err
		}
		owner, ok := KeyProfile(route)
		if !ok || owner == c.Profile || seen[[2]string{c.Session, owner}] {
			continue
		}
		seen[[2]string{c.Session, owner}] = true
		c.KeyProfile = owner
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tallied(ctx, q, out)
}

// crossedKeys lists sessions when session_key lies in another profile's namespace, excluding sessions already in routed.
func crossedKeys(ctx context.Context, q querier, routed []sessions.Crossing) ([]sessions.Crossing, error) {
	listed := map[string]bool{}
	for _, c := range routed {
		listed[c.Session] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT `+crossingRow+` FROM sessions s LEFT JOIN sessions p ON p.id = s.parent_session_id
		WHERE substr(s.session_key, 1, 6) = 'agent:' ORDER BY s.started_at, s.id`)
	if err != nil {
		return nil, err
	}
	var out []sessions.Crossing
	for rows.Next() {
		c, err := scanCrossing(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if c.KeyProfile == "" || c.KeyProfile == c.Profile || listed[c.Session] {
			continue
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tallied(ctx, q, out)
}

// routingColumns selects gateway_routing columns for scanRoutingRows.
const routingColumns = `scope, session_key, entry_json, updated_at`

// scanRoutingRows scans and closes rows into RoutingRow values.
func scanRoutingRows(rows *sql.Rows) ([]sessions.RoutingRow, error) {
	defer rows.Close()
	var out []sessions.RoutingRow
	for rows.Next() {
		var row sessions.RoutingRow
		var updated float64
		if err := rows.Scan(&row.Scope, &row.Key, &row.Entry, &updated); err != nil {
			return nil, err
		}
		row.Updated = fromSeconds(updated)
		out = append(out, row)
	}
	return out, rows.Err()
}

// RoutingRows returns all gateway_routing rows ordered by scope and session key, or nil if no database file exists.
func (a admin) RoutingRows(ctx context.Context) ([]sessions.RoutingRow, error) {
	if gone, err := a.absent(); err != nil || gone {
		return nil, err
	}
	var out []sessions.RoutingRow
	err := a.s.readRetrying(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT `+routingColumns+` FROM gateway_routing ORDER BY scope, session_key`)
		if err != nil {
			return err
		}
		out, err = scanRoutingRows(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RoutingRow returns the first matching routing row for keys under scope, or false if absent.
func (a admin) RoutingRow(ctx context.Context, scope string, keys []string) (sessions.RoutingRow, bool, error) {
	if gone, err := a.absent(); err != nil || gone || len(keys) == 0 {
		return sessions.RoutingRow{}, false, err
	}
	var found []sessions.RoutingRow
	err := a.s.readRetrying(ctx, func(db *sql.DB) error {
		found = nil
		for _, key := range keys {
			rows, err := db.QueryContext(ctx, `SELECT `+routingColumns+` FROM gateway_routing WHERE scope = ? AND session_key = ?`, scope, key)
			if err != nil {
				return err
			}
			if found, err = scanRoutingRows(rows); err != nil || len(found) > 0 {
				return err
			}
		}
		return nil
	})
	if err != nil || len(found) == 0 {
		return sessions.RoutingRow{}, false, err
	}
	return found[0], true, nil
}

// MessageRows counts all message rows for session across all visibility states, or 0 if no database file exists.
func (a admin) MessageRows(ctx context.Context, session string) (int64, error) {
	if gone, err := a.absent(); err != nil || gone {
		return 0, err
	}
	var count int64
	err := a.s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session).Scan(&count)
	})
	return count, err
}

// ChatProfiles returns the sorted profiles with chat keys appearing on sessions for platform and chat.
func (a admin) ChatProfiles(ctx context.Context, platform, chat string) ([]string, error) {
	if gone, err := a.absent(); err != nil || gone {
		return nil, err
	}
	var keys []string
	err := a.s.readRetrying(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT s.session_key FROM sessions s WHERE `+surfaceOf("s")+` = ? AND s.chat_id = ?
			AND substr(s.session_key, 1, 6) = 'agent:'`, platform, chat)
		if err != nil {
			return err
		}
		keys, err = collect(rows)
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, key := range keys {
		if owner, ok := KeyProfile(key); ok {
			out = append(out, owner)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Relabel moves each session and its family to the profile owning its chat key namespace, returning the count of moved sessions.
// Keys outside profile namespaces, already matching their profile, or naming unknown profiles are unchanged.
func (a admin) Relabel(ctx context.Context, ids []string) (int64, error) {
	wanted := wantedIDs(ids)
	if len(wanted) == 0 {
		return 0, nil
	}
	if gone, err := a.absent(); err != nil || gone {
		return 0, err
	}
	s := a.s
	// Pause sidecar directory moves while switching profiles.
	defer s.registry.Moving()()
	var relabelled int64
	var touched []string
	var to map[string]map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		relabelled, touched, to = 0, nil, map[string]map[string][]string{}
		done := map[string]bool{}
		var moved []string
		for _, id := range wanted {
			if done[id] {
				continue
			}
			var key sql.NullString
			var current string
			err := tx.QueryRowContext(ctx, `SELECT session_key, profile FROM sessions WHERE id = ?`, id).Scan(&key, &current)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			target, ok := KeyProfile(key.String)
			if !ok || target == current || !s.registry.HasProfile(target) {
				continue
			}
			family, left, err := s.moveFamily(ctx, tx, id, target)
			if err != nil {
				return err
			}
			for _, member := range family {
				done[member] = true
			}
			moved = append(moved, family...)
			if to[target] == nil {
				to[target] = map[string][]string{}
			}
			for was, members := range left {
				to[target][was] = append(to[target][was], members...)
				relabelled += int64(len(members))
			}
		}
		cut, err := s.severCrossed(ctx, tx, moved)
		if err != nil {
			return err
		}
		touched = touchedBy(moved, cut)
		return nil
	})
	if err != nil {
		return 0, err
	}
	if len(touched) > 0 {
		s.carried(to, touched)
	}
	return relabelled, nil
}

// touchedBy returns moved followed by any unparented IDs not already in moved.
func touchedBy(moved, cut []string) []string {
	out := slices.Clone(moved)
	for _, id := range cut {
		if !slices.Contains(moved, id) {
			out = append(out, id)
		}
	}
	return out
}

// Sever clears parent_session_id for sessions if their parent belongs to a different profile and bumps runtime_revision.
func (a admin) Sever(ctx context.Context, ids []string) (int64, error) {
	wanted := wantedIDs(ids)
	if len(wanted) == 0 {
		return 0, nil
	}
	if gone, err := a.absent(); err != nil || gone {
		return 0, err
	}
	listed, err := json.Marshal(wanted)
	if err != nil {
		return 0, err
	}
	var cut []string
	err = a.s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT c.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id
			WHERE c.id IN (SELECT value FROM json_each(?)) AND c.profile <> p.profile ORDER BY c.id`, string(listed))
		if err != nil {
			return err
		}
		if cut, err = collect(rows); err != nil {
			return err
		}
		return a.s.unparent(ctx, tx, cut)
	})
	if err != nil {
		return 0, err
	}
	if len(cut) > 0 {
		a.s.changed(cut...)
	}
	return int64(len(cut)), nil
}

// DropRoutingRows deletes gateway_routing rows matching the scope and key for each item in rows.
func (a admin) DropRoutingRows(ctx context.Context, rows []sessions.RoutingRow) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	if gone, err := a.absent(); err != nil || gone {
		return 0, err
	}
	var dropped int64
	err := a.s.write(ctx, func(tx *sql.Tx) error {
		dropped = 0
		for _, row := range rows {
			n, err := rowsChanged(ctx, tx, `DELETE FROM gateway_routing WHERE scope = ? AND session_key = ?`, row.Scope, row.Key)
			if err != nil {
				return err
			}
			dropped += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return dropped, nil
}

// AddRoutingRows inserts missing gateway_routing rows, skipping retired targets and rejecting invalid JSON entries.
func (a admin) AddRoutingRows(ctx context.Context, rows []sessions.RoutingRow) (int64, error) {
	var wanted []sessions.RoutingRow
	for _, row := range rows {
		if row.Key == "" || row.Entry == "" {
			continue
		}
		if err := entryJSON(row.Entry); err != nil {
			return 0, err
		}
		wanted = append(wanted, row)
	}
	if len(wanted) == 0 {
		return 0, nil
	}
	var added int64
	err := a.s.write(ctx, func(tx *sql.Tx) error {
		added = 0
		at := now()
		for _, row := range wanted {
			retired, err := entryRetired(ctx, tx, row.Entry)
			if err != nil {
				return err
			}
			if retired {
				continue
			}
			updated := at
			if !row.Updated.IsZero() {
				updated = seconds(row.Updated)
			}
			n, err := rowsChanged(ctx, tx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, ?, ?)
				ON CONFLICT (scope, session_key) DO NOTHING`, row.Scope, row.Key, row.Entry, updated)
			if err != nil {
				return err
			}
			added += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}

// TopicCrossings lists chat topic bindings labelled with a profile other than the one owning their chat key, or nil without creating the
// database when no database file exists.
func (a admin) TopicCrossings(ctx context.Context) ([]sessions.TopicCrossing, error) {
	if gone, err := a.absent(); err != nil || gone {
		return nil, err
	}
	db, done, err := a.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT profile, chat_id, thread_id, session_key, session_id FROM telegram_topic_bindings
		ORDER BY profile, chat_id, thread_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.TopicCrossing
	for rows.Next() {
		var c sessions.TopicCrossing
		if err := rows.Scan(&c.Profile, &c.Chat, &c.Thread, &c.Key, &c.Session); err != nil {
			return nil, err
		}
		if owner, ok := KeyProfile(c.Key); ok && owner != c.Profile {
			c.KeyProfile = owner
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// RelabelTopic moves a topic binding to its key's profile when it is still crossed and that profile binds no other session to the same
// topic, reporting whether it moved.
func (a admin) RelabelTopic(ctx context.Context, c sessions.TopicCrossing) (bool, error) {
	moved := false
	err := a.s.write(ctx, func(tx *sql.Tx) error {
		n, err := rowsChanged(ctx, tx, `UPDATE telegram_topic_bindings SET profile = ?, updated_at = ? WHERE profile = ? AND chat_id = ?
			AND thread_id = ? AND session_key = ? AND NOT EXISTS (SELECT 1 FROM telegram_topic_bindings t WHERE t.profile = ? AND
			t.chat_id = ? AND t.thread_id = ?)`, c.KeyProfile, now(), c.Profile, c.Chat, c.Thread, c.Key, c.KeyProfile, c.Chat, c.Thread)
		moved = n > 0
		return err
	})
	return moved, err
}
