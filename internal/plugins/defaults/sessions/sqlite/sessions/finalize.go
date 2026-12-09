package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// recoveredSource is the source of a stand-in session, which a partial rescue makes for the messages whose session row it lost
const recoveredSource = "recovered"

// standInTitle is the title of the nth stand-in session. The number skips every title that a session already has, so no two sessions
// share a title
const standInTitle = "[recovered %d] session metadata was unreadable"

// remadeKeys selects the state_meta keys that belong to the database file and its search indexes and not to the sessions: the backfill,
// detach and deferral markers of the search indexes and the identity of the file. A rescued database makes its own, so the damaged file's
// keys never stay in it
const remadeKeys = `key GLOB 'fts_*' OR key = 'db_file_generation'`

// clearedTimes lists the session times that may be empty, which a rescue empties when the damage left a value outside the trust window
var clearedTimes = []string{"ended_at", "last_activity_at", "last_read_at", "compression_failure_cooldown_until", "compression_recovery_deadline"}

// keyRef is one foreign key of the rescued database: the child table with its columns, and the parent table with the columns they name.
// A child row whose key names no parent row has its columns cleared when the key is clearable, which it is when every column takes NULL
// and none is part of the primary key. Otherwise the row is deleted
type keyRef struct {
	child, parent string
	from, to      []string
	clearable     bool
}

// counter is the key of the rescue report that counts the child rows this foreign key cleared or deleted. The links from a session to
// its parent and to its prompts keep the names the upstream report gives them
func (r keyRef) counter() string {
	switch {
	case r.clearable && r.child == "sessions" && r.parent == "sessions":
		return "sessions_parent_cleared"
	case r.clearable && r.parent == "system_prompts":
		return "session_prompt_refs_cleared"
	case r.clearable:
		return r.child + "_" + strings.Join(r.from, "_") + "_cleared"
	}
	return r.child + "_removed"
}

// dangling is the SQL condition for a row of the child table whose key names no row of the parent table. A key with a NULL in any of
// its columns names nothing, which is how SQLite checks a foreign key too
func (r keyRef) dangling() string {
	child := sqlitex.Quote(r.child)
	var set, match []string
	for i, from := range r.from {
		column := child + "." + sqlitex.Quote(from)
		set = append(set, column+" IS NOT NULL")
		match = append(match, "parent_row."+sqlitex.Quote(r.to[i])+" = "+column)
	}
	return strings.Join(set, " AND ") + " AND NOT EXISTS (SELECT 1 FROM " + sqlitex.Quote(r.parent) + " AS parent_row WHERE " +
		strings.Join(match, " AND ") + ")"
}

// unused is the SQL condition for a row of the parent table that no child row names through this foreign key. SQLite reads the keys the
// child rows name once for the whole statement, so a child column without an index is not read again for each parent row
func (r keyRef) unused() string {
	parent := sqlitex.Quote(r.parent)
	keys, named, set := make([]string, len(r.from)), make([]string, len(r.from)), make([]string, len(r.from))
	for i, from := range r.from {
		keys[i] = parent + "." + sqlitex.Quote(r.to[i])
		named[i] = "child_row." + sqlitex.Quote(from)
		set[i] = named[i] + " IS NOT NULL"
	}
	return "(" + strings.Join(keys, ", ") + ") NOT IN (SELECT " + strings.Join(named, ", ") + " FROM " + sqlitex.Quote(r.child) +
		" AS child_row WHERE " + strings.Join(set, " AND ") + ")"
}

// keyRefs reads every foreign key that the ordinary tables of the database declare, by child table in name order
func keyRefs(ctx context.Context, q querier) ([]keyRef, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		AND COALESCE(sql, '') NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	tables, err := collect(rows)
	if err != nil {
		return nil, err
	}
	var refs []keyRef
	for _, table := range tables {
		found, err := tableRefs(ctx, q, table)
		if err != nil {
			return nil, err
		}
		refs = append(refs, found...)
	}
	return refs, nil
}

// tableRefs reads the foreign keys that the table declares, in the order the table declares them. A key that names no parent columns
// names the parent's primary key
func tableRefs(ctx context.Context, q querier, table string) ([]keyRef, error) {
	rows, err := q.QueryContext(ctx, `SELECT name, "notnull" <> 0 OR pk > 0 FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	required := map[string]bool{}
	for rows.Next() {
		var name string
		var refusesNull bool
		if err := rows.Scan(&name, &refusesNull); err != nil {
			rows.Close()
			return nil, err
		}
		required[name] = refusesNull
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rows, err = q.QueryContext(ctx, `SELECT "id", "table", "from", "to" FROM pragma_foreign_key_list(?) ORDER BY "id", "seq"`, table)
	if err != nil {
		return nil, err
	}
	var refs []keyRef
	at := map[int64]int{}
	for rows.Next() {
		var id int64
		var parent, from string
		var to sql.NullString
		if err := rows.Scan(&id, &parent, &from, &to); err != nil {
			rows.Close()
			return nil, err
		}
		i, seen := at[id]
		if !seen {
			i = len(refs)
			at[id] = i
			refs = append(refs, keyRef{child: table, parent: parent, clearable: true})
		}
		refs[i].from = append(refs[i].from, from)
		refs[i].to = append(refs[i].to, to.String)
		if required[from] {
			refs[i].clearable = false
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i, r := range refs {
		if !slices.Contains(r.to, "") {
			continue
		}
		keyRows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk`, r.parent)
		if err != nil {
			return nil, err
		}
		key, err := collect(keyRows)
		if err != nil {
			return nil, err
		}
		if len(key) != len(r.from) {
			return nil, fmt.Errorf("the foreign key from %s to %s names no columns, and the primary key of %s has %d", r.child, r.parent, r.parent,
				len(key))
		}
		refs[i].to = key
	}
	return refs, nil
}

// rowsChanged runs the statement and returns how many rows it changed itself, leaving out the rows its triggers changed
func rowsChanged(ctx context.Context, q querier, query string, args ...any) (int64, error) {
	result, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// rescueTx runs fn in one transaction on the rescued database and commits it, or rolls it back when fn fails
func rescueTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// finalize puts the rescued database at output in order and returns, by step, how many rows each step changed. A partial rescue first
// keeps the messages whose session row it lost under a stand-in session, then clears every link that names a row the rescue lost and
// deletes every row that belongs to one, which keep keeps beside the new database. Every rescue then deletes the prompts that no session
// uses, resets the settings and the display notes that are not JSON, mends the times outside the trust window, gives every message whose
// first copy was lost the place of its earliest kept copy, clears the owners and the conversation ids that name a lost session, rebuilds
// the search indexes and the counts, and leaves out the markers and the change feed that belong to the damaged file or to the rescue itself
func finalize(ctx context.Context, output string, partial bool, keep *keeper) (map[string]int64, error) {
	if err := registerFunctions(); err != nil {
		return nil, err
	}
	uri, err := sqlitex.URI(output, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(0)")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	refs, err := keyRefs(ctx, db)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{"total_removed_or_relinked": 0}
	if partial {
		if err := rescueTx(ctx, db, func(tx *sql.Tx) error { return cleanOrphans(ctx, tx, refs, counts, keep) }); err != nil {
			return nil, err
		}
	}
	err = rescueTx(ctx, db, func(tx *sql.Tx) error {
		// A prompt stays while any link of a session names it
		var kept []string
		for _, r := range refs {
			if r.parent == "system_prompts" {
				kept = append(kept, r.unused())
			}
		}
		if len(kept) > 0 {
			n, err := rowsChanged(ctx, tx, `DELETE FROM system_prompts WHERE `+strings.Join(kept, " AND "))
			if err != nil {
				return err
			}
			counts["system_prompts_removed"] += n
		}
		// The damage can leave JSON that the store's own SQL refuses to change, so settings and display notes that are not JSON are reset
		for _, step := range []struct{ key, query string }{
			{"model_config_reset", `UPDATE sessions SET model_config = '{}' WHERE model_config IS NOT NULL AND json_valid(model_config) = 0`},
			{"display_metadata_reset", `UPDATE messages SET display_metadata = NULL WHERE display_metadata IS NOT NULL
				AND json_valid(display_metadata) = 0`},
		} {
			n, err := rowsChanged(ctx, tx, step.query)
			if err != nil {
				return err
			}
			counts[step.key] = n
		}
		n, err := repairTimes(ctx, tx, now())
		if err != nil {
			return err
		}
		counts["timestamps_repaired"] = n
		if n, err = reslot(ctx, tx); err != nil {
			return err
		}
		counts["display_slots_reset"] = n
		// No process owns a session of a new database, and a conversation id that names a lost session names the session itself again
		for _, step := range []struct{ key, query string }{
			{"owners_cleared", `UPDATE sessions SET owner = '', owner_since = NULL WHERE owner <> '' OR owner_since IS NOT NULL`},
			{"conversations_mended", `UPDATE sessions SET conversation_id = id WHERE conversation_id = ''
				OR NOT EXISTS (SELECT 1 FROM sessions AS root WHERE root.id = sessions.conversation_id)`},
		} {
			n, err := rowsChanged(ctx, tx, step.query)
			if err != nil {
				return err
			}
			counts[step.key] = n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = rescueTx(ctx, db, func(tx *sql.Tx) error {
		statements := []string{`DELETE FROM state_meta WHERE ` + remadeKeys}
		for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
			statements = append(statements, `INSERT INTO `+i.table+`(`+i.table+`) VALUES ('rebuild')`)
		}
		// The counts go before the change feed is emptied, because the triggers of every session they update write to the feed. The feed
		// and its numbering start over, so a watcher of the new database starts from its first change
		statements = append(statements, `UPDATE sessions SET message_count = (SELECT COUNT(*) FROM messages AS m WHERE m.session_id = sessions.id
			AND m.active = 1), tool_call_count = COALESCE((SELECT SUM(json_array_length(m.tool_calls)) FROM messages AS m
			WHERE m.session_id = sessions.id AND m.active = 1 AND json_valid(m.tool_calls)), 0)`, recountStored,
			`DELETE FROM changes`, `DELETE FROM sqlite_sequence WHERE name = 'changes'`)
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// cleanOrphans reconciles, in the transaction, the rows that name a row a partial rescue lost. Stand-in sessions come first, so no message
// is ever deleted for the lack of its session row. Then every clearable link to a lost row is cleared, every row of a foreign key that
// can't be cleared is deleted until no deletion leaves another row without its parent, and so is every compression lock of a lost
// session. keep keeps every deleted row beside the new database with the row it lost, so the rescue drops none of them.
// total_removed_or_relinked counts what was cleared or deleted, and leaves out the stand-ins, which keep rows
func cleanOrphans(ctx context.Context, tx *sql.Tx, refs []keyRef, counts map[string]int64, keep *keeper) error {
	if err := standIns(ctx, tx, counts); err != nil {
		return err
	}
	counted := refsCounters(refs)
	if !slices.Contains(counted, "compression_locks_removed") {
		counted = append(counted, "compression_locks_removed")
	}
	for _, key := range counted {
		counts[key] = 0
	}
	for _, r := range refs {
		if !r.clearable {
			continue
		}
		set := make([]string, len(r.from))
		for i, from := range r.from {
			set[i] = sqlitex.Quote(from) + " = NULL"
		}
		n, err := rowsChanged(ctx, tx, `UPDATE `+sqlitex.Quote(r.child)+` SET `+strings.Join(set, ", ")+` WHERE `+r.dangling())
		if err != nil {
			return err
		}
		counts[r.counter()] += n
	}
	for {
		var removed int64
		for _, r := range refs {
			if r.clearable {
				continue
			}
			n, err := keptDelete(ctx, tx, keep, r.child, r.dangling(), "the "+r.parent+" row it names was lost")
			if err != nil {
				return err
			}
			counts[r.counter()] += n
			removed += n
		}
		if removed == 0 {
			break
		}
	}
	n, err := keptDelete(ctx, tx, keep, "compression_locks", `NOT EXISTS (SELECT 1 FROM sessions WHERE sessions.id = compression_locks.session_id)`,
		"the sessions row it names was lost")
	if err != nil {
		return err
	}
	counts["compression_locks_removed"] += n
	var total int64
	for _, key := range counted {
		total += counts[key]
	}
	counts["total_removed_or_relinked"] = total
	return nil
}

// keptDelete deletes, in the transaction, the rows of the table that the condition selects, after keep took each with its row id and why
// it goes, and returns how many it deleted
func keptDelete(ctx context.Context, tx *sql.Tx, keep *keeper, table, where, why string) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT rowid, * FROM `+sqlitex.Quote(table)+` WHERE `+where)
	if err != nil {
		return 0, err
	}
	columns, err := rows.Columns()
	if err != nil {
		rows.Close()
		return 0, err
	}
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			rows.Close()
			return 0, err
		}
		if err := keep.keep(ctx, table, columns[1:], values[1:], why, table, values[0]); err != nil {
			rows.Close()
			return 0, err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	return rowsChanged(ctx, tx, `DELETE FROM `+sqlitex.Quote(table)+` WHERE `+where)
}

// refsCounters returns the report keys of the foreign keys, each once, in the order of the keys
func refsCounters(refs []keyRef) []string {
	var keys []string
	seen := map[string]bool{}
	for _, r := range refs {
		if key := r.counter(); !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

// standIns makes, in the transaction, a stand-in session for every session id that messages name and no session row has, so the messages
// stay. The earliest messages get the first stand-in. A stand-in starts at its earliest message, has the source recovered and a title
// no session has, and belongs to the profile that the kept rows give it: a session that continues or descends from it, its local receipt,
// its chat topic or a delegation it sent. With none of those, it takes the profile with the most kept sessions, and the default profile
// when no session was kept
func standIns(ctx context.Context, tx *sql.Tx, counts map[string]int64) error {
	counts["sessions_reconstructed"], counts["messages_retained"] = 0, 0
	rows, err := tx.QueryContext(ctx, `SELECT m.session_id, MIN(m.timestamp), COUNT(*) FROM messages AS m WHERE m.session_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM sessions WHERE sessions.id = m.session_id) GROUP BY m.session_id ORDER BY 2, 1`)
	if err != nil {
		return err
	}
	type orphan struct {
		id    string
		start any
		count int64
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.id, &o.start, &o.count); err != nil {
			rows.Close()
			return err
		}
		if o.start == nil {
			o.start = 0.0
		}
		orphans = append(orphans, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(orphans) == 0 {
		return nil
	}
	most := profile.Default
	err = tx.QueryRowContext(ctx, `SELECT profile FROM sessions WHERE source <> ? AND profile <> '' GROUP BY profile ORDER BY COUNT(*) DESC, profile
		LIMIT 1`, recoveredSource).Scan(&most)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// The titles of the stand-ins that earlier rescues made are read once, since no index orders the sessions by title alone
	rows, err = tx.QueryContext(ctx, `SELECT title FROM sessions WHERE title LIKE ?`, strings.Replace(standInTitle, "%d", "%", 1))
	if err != nil {
		return err
	}
	titles, err := collect(rows)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, title := range titles {
		taken[title] = true
	}
	number := 1
	for _, o := range orphans {
		var owner string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(
			(SELECT s.profile FROM sessions AS s WHERE (s.parent_session_id = ?1 OR s.conversation_id = ?1) AND s.profile <> ''
				ORDER BY s.started_at, s.id LIMIT 1),
			(SELECT r.profile FROM session_receipts AS r WHERE r.session_id = ?1 AND r.profile <> ''),
			(SELECT b.profile FROM telegram_topic_bindings AS b WHERE b.session_id = ?1 AND b.profile <> '' ORDER BY b.linked_at LIMIT 1),
			(SELECT d.profile FROM async_delegations AS d WHERE d.parent_session_id = ?1 AND d.profile <> '' ORDER BY d.dispatched_at LIMIT 1),
			?2)`, o.id, most).Scan(&owner); err != nil {
			return err
		}
		title := fmt.Sprintf(standInTitle, number)
		for taken[title] {
			number++
			title = fmt.Sprintf(standInTitle, number)
		}
		taken[title] = true
		n, err := rowsChanged(ctx, tx, `INSERT INTO sessions (id, profile, source, started_at, title, title_source, message_count)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, o.id, owner, recoveredSource, o.start, title, sessions.TitleUser, o.count)
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("the stand-in session for the messages of %s was not made", o.id)
		}
		counts["sessions_reconstructed"]++
		counts["messages_retained"] += o.count
	}
	return nil
}

// trusted is the SQL condition for a time in the trust window. A value that is not a number, which damage can leave, is outside it
func trusted(column string) string {
	return column + " BETWEEN " + strconv.FormatFloat(sessions.InstantFloor, 'f', -1, 64) + " AND " +
		strconv.FormatFloat(sessions.InstantCeiling, 'f', -1, 64)
}

// repairTimes mends, in the transaction, every time of a message or a session outside the trust window, and returns how many it mended.
// The damage can decode a cell as a number far outside any date, which would pin the session at the top of every list and break every
// reader that turns it into a date. A message takes the time of the nearest message before it in its session with a trusted time, so
// the order stays, then that of the nearest one after it, then the start of its session, then at. A session starts at its earliest
// message, else at at, and an empty-able session time outside the window is emptied
func repairTimes(ctx context.Context, tx *sql.Tx, at float64) (int64, error) {
	n, err := rowsChanged(ctx, tx, `UPDATE messages SET timestamp = COALESCE(
		(SELECT p.timestamp FROM messages AS p WHERE p.session_id = messages.session_id AND p.id < messages.id AND `+trusted("p.timestamp")+`
			ORDER BY p.id DESC LIMIT 1),
		(SELECT n.timestamp FROM messages AS n WHERE n.session_id = messages.session_id AND n.id > messages.id AND `+trusted("n.timestamp")+`
			ORDER BY n.id LIMIT 1),
		(SELECT s.started_at FROM sessions AS s WHERE s.id = messages.session_id AND `+trusted("s.started_at")+`),
		?) WHERE NOT (`+trusted("timestamp")+`)`, at)
	if err != nil {
		return 0, err
	}
	repaired := n
	if n, err = rowsChanged(ctx, tx, `UPDATE sessions SET started_at = COALESCE((SELECT MIN(m.timestamp) FROM messages AS m
		WHERE m.session_id = sessions.id AND `+trusted("m.timestamp")+`), ?) WHERE NOT (`+trusted("started_at")+`)`, at); err != nil {
		return 0, err
	}
	repaired += n
	for _, column := range clearedTimes {
		if n, err = rowsChanged(ctx, tx, `UPDATE sessions SET `+column+` = NULL WHERE NOT (`+trusted(column)+`)`); err != nil {
			return 0, err
		}
		repaired += n
	}
	return repaired, nil
}

// reslot gives, in the transaction, every message whose display slot does not name a kept row of the same message the place of its
// earliest kept copy, and returns how many slots it changed. The slot of a row is the id of the first row the session stored of its
// message, so a rescue that lost that first row would leave the slot naming nothing. Each such message has its slots set again the way
// an insert sets them: the earliest kept row of the message in the session gets NULL, and every later row its id, so the message keeps
// one place and shows once
func reslot(ctx context.Context, tx *sql.Tx) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT m.session_id, m.message_uid FROM messages AS m WHERE m.display_slot IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM messages AS earliest WHERE earliest.id = m.display_slot AND earliest.session_id = m.session_id
			AND earliest.message_uid = m.message_uid)`)
	if err != nil {
		return 0, err
	}
	type message struct{ session, uid string }
	var broken []message
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.session, &m.uid); err != nil {
			rows.Close()
			return 0, err
		}
		broken = append(broken, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	var changed int64
	for _, m := range broken {
		n, err := rowsChanged(ctx, tx, `UPDATE messages SET display_slot = NULLIF((SELECT MIN(earliest.id) FROM messages AS earliest
			WHERE earliest.session_id = ?1 AND earliest.message_uid = ?2), id) WHERE session_id = ?1 AND message_uid = ?2
			AND display_slot IS NOT NULLIF((SELECT MIN(earliest.id) FROM messages AS earliest WHERE earliest.session_id = ?1
				AND earliest.message_uid = ?2), id)`, m.session, m.uid)
		if err != nil {
			return 0, err
		}
		changed += n
	}
	return changed, nil
}
