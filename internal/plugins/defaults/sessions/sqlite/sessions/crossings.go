package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Profile repair in the one store file that holds every profile. A session belongs to the profile its row names, a chat key names the
// profile whose namespace it lies in, and a route names the profile of its key. The finders list the sessions where these disagree: a
// parent in another profile, a route of another profile that leads into the session, and a chat key in the namespace of another profile.
// The fixers settle them in place. A move of sessions to another profile carries their chat keys, their routes and what names them into
// the namespace of the profile they move to, and detaches each parent link the move leaves between two profiles, so a move makes no
// crossing of its own

// splitKey returns the profile whose chat namespace begins the key, the reverse of sessions.ChatNamespace, and the rest of the key after
// that namespace: default for agent:main:, main for agent:main~: and the profile id that any other namespace names. A key with fewer than
// three parts, a first part other than agent or an empty namespace lies in no profile namespace, which another producer minted or a row
// that has no chat holds, and returns false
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

// KeyProfile returns the profile whose chat namespace begins the key, the reverse of sessions.ChatNamespace, and false for a key in no
// profile namespace
func KeyProfile(key string) (string, bool) {
	owner, _, ok := splitKey(key)
	return owner, ok
}

// rehomed returns the key in the chat namespace of the profile: the key itself when it lies there already, and the namespace of the
// profile followed by the rest of the key when it lies in another. A key in no profile namespace returns false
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

// rehomeObject points the profile that a stored JSON object names, and the profile that its origin names, at the profile, and moves the
// session key in it into the namespace of the profile. A routing entry, the origin of a session and the entry of a receipt have this form.
// A field the object does not hold as text stays as it is. It reports whether the object changed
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

// rehomedJSON returns the stored JSON object text with rehomeObject applied for the profile, in the form the store writes receipts in, and
// false with the text unchanged when that changed nothing or the text is no JSON object
func rehomedJSON(text, profile string) (string, bool, error) {
	return restamped(text, func(object *jsonx.Object) bool { return rehomeObject(object, profile) })
}

// rehome carries what names the moved sessions into the chat namespace of the profile they moved to, in the caller's write, so no chat of
// a profile they left routes into them: their chat keys and origins, the routes that lead into them, the cleanup streak of each chat key
// that moved and that no route or session holds any more, the conversation keys that API clients declared for them, their API receipts,
// the local receipts whose conversation they continue, and the chat topics that another profile bound to them. A route or a declared key
// that the profile holds already for the same chat keeps its place, and the moved one that would collide with it goes, as upstream's move
// of a routing row lets the row already there win. A topic goes, because the bot of the profile the session left opened it, and the bot of
// the profile it moved to can't post into it. A key in no profile namespace belongs to another producer and stays as it is
func rehome(ctx context.Context, tx *sql.Tx, moved []string, profile string) error {
	if len(moved) == 0 {
		return nil
	}
	data, err := json.Marshal(moved)
	if err != nil {
		return err
	}
	listed := string(data)
	// renames has each chat key that a moved session or a route left, with the key it moved to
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

// rehomeKeys moves the chat key and the origin of each session that the JSON array listed names into the namespace of the profile, and
// records each key that moved in renames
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

// rehomeRoutes moves each route, in any scope, whose entry names one of the sessions of the JSON array listed into the namespace of the
// profile, with its entry pointed at the profile, and records each key that moved in renames. A route whose new key the scope holds
// already goes, because the route the profile has for that chat wins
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

// rehomeStreaks moves the cleanup streak of each chat key in renames to the key it moved to, once no route and no session holds the old
// key any more, so the streak follows the chat it counted. A streak the new key has already wins, and the old key's streak goes. An old key
// that a route or a session still holds names a chat of its own profile, which keeps its streak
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

// rehomeDeclared moves each conversation key that API clients declared for one of the sessions of the JSON array listed into the namespace
// of the profile. A key that another session holds there already keeps it, and the moved one goes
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

// rehomeReceipts points the receipts of the sessions of the JSON array listed at the profile. An API receipt takes the profile as its
// profile, and its route, its declared key and its routing entry follow. A local receipt whose conversation now continues in one of the
// sessions takes its route and its routing entry along, because the route targets that session, and keeps its profile, because its
// creation id is derived from that (authority.LocalID). A receipt that does not read as a JSON object stays as it is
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

// dropTopics deletes the chat topics, in every topic binding table the schema declares, that a profile other than the one given bound to
// one of the sessions of the JSON array listed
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

// severCrossed detaches each session from its parent when one of the two is among the moved sessions and the two sit in different profiles
// now, in the caller's write, and returns the sessions it detached. A move takes a whole conversation with the subagent conversations below
// it, so only a link that the move cut crosses: the parent of a moved conversation, and a branch, a fork or a spawned session made from a
// moved session, as upstream's move keeps a parent only in the store the session lands in and detaches the children it leaves behind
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

// unparent clears the parent of each session in the caller's write and moves its revision forward, as a delete does for a session it
// leaves without its parent. None that another live process runs is changed under it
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

// carried runs once a move of sessions to other profiles committed, given the moved sessions by the profile each moved to and then by the
// profile each left, and every session the move changed. The files and folders that the moved sessions keep beside the store follow them
// before the watchers hear of the move, so a window that looks again finds them in the new profile. This process may run one of the moved
// sessions, which belongs to another profile now, so the registry then tells every OnOwning listener to check its sessions again
func (s *store) carried(to map[string]map[string][]string, touched []string) {
	for _, target := range slices.Sorted(maps.Keys(to)) {
		for _, was := range slices.Sorted(maps.Keys(to[target])) {
			s.registry.Moved(s.config.In(was), s.config.In(target), to[target][was])
		}
	}
	s.changed(touched...)
	s.registry.Owning()
}

// wantedIDs returns the ids that are not empty, sorted, each once
func wantedIDs(ids []string) []string {
	out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" })
	slices.Sort(out)
	return slices.Compact(out)
}

// absent reports whether the store has no file: the store has none open and the file the settings name is not there. A read then answers
// empty and a fixer then finds nothing to change, and neither makes the file
func (a admin) absent() (bool, error) {
	path, err := a.file()
	if err != nil {
		return false, err
	}
	return !fsx.IsFile(path), nil
}

// crossingTally reads how many message rows the session has, and whether the admission or the worker ledger refers to it, for a crossing
const crossingTally = `SELECT (SELECT COUNT(*) FROM messages WHERE session_id = ?1),
	EXISTS (SELECT 1 FROM admissions WHERE session_id = ?1) OR EXISTS (SELECT 1 FROM worker_executions WHERE session_id = ?1)`

// crossingRow reads a session row s with its parent row p as a crossing: the id, the profile, the chat key and the parent, each empty when
// it is not stored, and the parent profile, empty without a parent row
const crossingRow = `s.id, s.profile, COALESCE(s.session_key, ''), COALESCE(s.parent_session_id, ''), COALESCE(p.profile, '')`

// Crossed lists the sessions where a profile disagrees with itself, each kind in the order the sessions started and then by id, over one
// view of the store, and reads nothing from a store that has no file. Parents holds every session whose parent is in another profile.
// Routed holds every session that a route of another profile leads into, once for each such profile, with that profile as KeyProfile.
// Mislabelled holds every other session whose chat key lies in the namespace of another profile, with that profile as KeyProfile. A key
// in no profile namespace names no profile, so it crosses nothing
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
	// A view that a write broke into is read once more, and the second read answers whatever came of it, as a replay does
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

// scanCrossing reads one row that starts with crossingRow as a crossing, with the profile of its chat key as KeyProfile when the key lies
// in a profile namespace, and scans the columns after it into more
func scanCrossing(row scanner, more ...any) (sessions.Crossing, error) {
	var c sessions.Crossing
	if err := row.Scan(append([]any{&c.Session, &c.Profile, &c.Key, &c.Parent, &c.ParentProfile}, more...)...); err != nil {
		return c, err
	}
	c.KeyProfile, _ = KeyProfile(c.Key)
	return c, nil
}

// tallied fills the message count and the ledger mark of each crossing
func tallied(ctx context.Context, q querier, list []sessions.Crossing) error {
	for i := range list {
		if err := q.QueryRowContext(ctx, crossingTally, list[i].Session).Scan(&list[i].Messages, &list[i].Ledgered); err != nil {
			return err
		}
	}
	return nil
}

// crossedParents lists the sessions whose parent is in another profile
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

// crossedRoutes lists the sessions that a route in the namespace of another profile leads into, once for each such profile, with that
// profile as KeyProfile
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

// crossedKeys lists the sessions whose chat key lies in the namespace of another profile, apart from the sessions routed lists already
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

// routingColumns are the columns of a routing row that scanRoutingRows reads
const routingColumns = `scope, session_key, entry_json, updated_at`

// scanRoutingRows reads every row of rows in routingColumns, and closes rows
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

// RoutingRows returns every routing row in every scope, by scope and then by chat key, and none from a store that has no file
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

// RoutingRow returns the routing row of the first key in keys, in order, that has one under the scope, read over one reader, and false when
// none has one or the store has no file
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

// MessageRows counts every message row of the session, active, archived and compacted ones alike, and 0 for a store that has no file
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

// ChatProfiles returns, sorted, the profiles whose chat keys the sessions of the chat on the platform carry: the chat id of each session,
// on the chat app that holds the session now or else the one that made it, with a chat key in a profile namespace. A store that has no
// file has none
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

// Relabel moves each session to the profile whose chat namespace holds its chat key, with its whole conversation and every subagent
// conversation below it, in one write that reads each key again, and returns how many sessions changed profile. A session whose key lies
// in no profile namespace or in its own profile's namespace, or names a profile that does not exist, stays where it is. The move is Move's:
// titles the profile holds get the next free number, chat keys, routes and receipts follow the sessions, parent links the move leaves
// between two profiles are detached, and the files beside the store follow once the write commits. A session another live process runs
// refuses the write
func (a admin) Relabel(ctx context.Context, ids []string) (int64, error) {
	wanted := wantedIDs(ids)
	if len(wanted) == 0 {
		return 0, nil
	}
	if gone, err := a.absent(); err != nil || gone {
		return 0, err
	}
	s := a.s
	// The files beside the store stay still from before the profiles change until they followed the moved sessions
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

// touchedBy returns the moved sessions, then each detached session that did not move, so the watchers hear of each once
func touchedBy(moved, cut []string) []string {
	out := slices.Clone(moved)
	for _, id := range cut {
		if !slices.Contains(moved, id) {
			out = append(out, id)
		}
	}
	return out
}

// Sever detaches each session whose parent is in another profile from that parent, in one write that reads the crossing again, and returns
// how many sessions it detached. Only the parent link goes: the session keeps its own profile, its messages and its relation, and its
// revision moves forward, as a delete moves the revision of a session it detaches. A session whose parent is in its own profile now, or
// that has no parent, stays as it is, and a session another live process runs refuses the write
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

// DropRoutingRows deletes the routing row of each scope and chat key in rows, in one write, and returns how many it deleted. The entry and
// the time of a row in rows play no part, and a store that has no file has none to delete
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

// AddRoutingRows inserts each routing row whose scope and chat key have no row yet, in one write, and returns how many it inserted. A row
// that the store has for the scope and the key already stays as it is, because the route a chat app loads wins. A row without a key or an
// entry is left out, an entry that names a session a delete retired is skipped as every route save skips it, and an entry that is not JSON
// the store can read refuses the whole write as invalid_params. A row without a time takes the time of the write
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
