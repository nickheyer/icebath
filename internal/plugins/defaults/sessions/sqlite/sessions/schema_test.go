package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// openDB opens the database at the data source name on one connection, after the store's SQL functions are known to the driver
func openDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// declaredDB opens the database at the data source name and runs every schema fragment on it, with the goal's key index after the tables
// as a store without other indexed keys makes it
func declaredDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db := openDB(t, name)
	for i, ddl := range slices.Concat(tableFragments, keyIndexes(), searchFragments) {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatalf("fragment %d: %v", i, err)
		}
	}
	return db
}

// execer returns a function that runs a statement on the database and fails the test when the statement fails
func execer(t *testing.T, db *sql.DB) func(query string, args ...any) {
	return func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

// firstColumn returns the first column from every row that the query returns
func firstColumn(t *testing.T, q querier, query string, args ...any) []string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	out, err := collect(rows)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// columnIn reports whether the declared table has the column, and returns the column. A missing table has no columns
func columnIn(table *sqlitex.Table, name string) (sqlitex.Column, bool) {
	if table == nil {
		return sqlitex.Column{}, false
	}
	for _, c := range table.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return sqlitex.Column{}, false
}

// Every schema fragment runs in the design order and adds tables or objects to the ones before it, and the declared shape has every
// table, column, index and trigger that the core, display and list revision fragments write
func TestEveryFragmentDeclares(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tableFragments, []string{schema, authoritySchema, coordinationSchema, workersSchema, gatewaySchema, displaySchema,
		housekeepingSchema}) || !slices.Equal(searchFragments, []string{ftsSchema, trigramSchema, bigramSchema}) {
		t.Fatal("the schema fragments run in another order")
	}
	fragments := slices.Concat(tableFragments, searchFragments)
	before := 0
	for i := range fragments {
		shape, err := sqlitex.Declare(ctx, fragments[:i+1]...)
		if err != nil {
			t.Fatalf("fragment %d does not declare: %v", i, err)
		}
		if count := len(shape.Tables) + len(shape.Objects); count <= before {
			t.Errorf("fragment %d declares nothing new", i)
		} else {
			before = count
		}
	}
	shape, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string][]string{
		"sessions": {"runtime_revision", "runtime_generation", "git_metadata_generation", "expiry_finalized", "billing_mode",
			"last_activity_provenance", "transport_profile", "prompt_cache_clock", "project_id", "fork_after_row_id", "handoff_claimer", "tools_hash"},
		"messages": {"effect_disposition", "display_slot", "tool_call_uids", "tool_call_uid", "display_metadata", "admission", "once_key",
			"platform_message_id", "observed"},
		"session_model_usage":      {"billing_mode", "cost_status", "cost_source"},
		"message_reactions":        {"seq", "message_id", "session_id", "author", "emoji", "at", "seen"},
		"conversation_generations": {"source", "session_key", "generation"},
	}
	for table, names := range columns {
		declared, ok := shape.Tables[table]
		if !ok {
			t.Errorf("the table %s is missing", table)
			continue
		}
		for _, name := range names {
			if _, ok := columnIn(declared, name); !ok {
				t.Errorf("the column %s.%s is missing", table, name)
			}
		}
	}
	for table, names := range map[string][]string{"messages": {"display_identity", "display_order"}} {
		for _, name := range names {
			if _, ok := columnIn(shape.Tables[table], name); ok {
				t.Errorf("the column %s.%s exists", table, name)
			}
		}
	}
	sessionsTable := shape.Tables["sessions"]
	for name, nullable := range map[string]bool{"runtime_revision": false, "runtime_generation": false, "git_metadata_generation": false,
		"expiry_finalized": false, "fork_after_row_id": false, "billing_mode": true, "last_activity_provenance": true, "handoff_claimer": true,
		"tools_hash": true} {
		if c, ok := columnIn(sessionsTable, name); ok && c.NotNull == nullable {
			t.Errorf("sessions.%s must be filled: %v, want %v", name, c.NotNull, !nullable)
		}
	}
	if c, _ := columnIn(sessionsTable, "tools_hash"); !c.Links {
		t.Error("sessions.tools_hash does not link to system_prompts")
	}
	if usage, ok := shape.Tables["session_model_usage"]; !ok || !slices.Equal(usage.Key, []string{"session_id", "model", "billing_provider",
		"billing_base_url", "billing_mode", "task"}) {
		t.Error("session_model_usage is keyed by other columns")
	}
	objects := map[string]string{
		"idx_sessions_project_id": sqlitex.Index, "idx_sessions_tool_names": sqlitex.Index, "idx_messages_once": sqlitex.Index,
		"idx_messages_session_call_uid": sqlitex.Index, "idx_messages_session_archived": sqlitex.Index,
		"idx_messages_session_shown": sqlitex.Index, "idx_messages_session_time": sqlitex.Index,
		"idx_messages_session_state_time": sqlitex.Index, "idx_messages_assistant_calls_by_session": sqlitex.Index,
		"idx_messages_platform_msg_id": sqlitex.Index, "idx_session_model_usage_session": sqlitex.Index,
		"idx_session_model_usage_model": sqlitex.Index, "idx_messages_display_page": sqlitex.Index, "idx_reactions_unseen": sqlitex.Index,
		"sessions_list_revision_insert": sqlitex.Trigger, "sessions_list_revision_delete": sqlitex.Trigger,
		"sessions_list_revision_update": sqlitex.Trigger,
	}
	for name, kind := range objects {
		if o, ok := shape.Objects[name]; !ok || o.Type != kind {
			t.Errorf("the %s %s is missing", kind, name)
		}
	}
	for name, want := range map[string]string{
		"idx_messages_session_shown": `CREATE INDEX idx_messages_session_shown ON messages(session_id, COALESCE(display_slot, id), id, model_only,
			active, compacted)`,
		"idx_messages_display_page": `CREATE INDEX idx_messages_display_page ON messages(session_id, COALESCE(display_slot, id), active DESC,
			id DESC) WHERE (active = 1 OR compacted = 1) AND model_only = 0`,
	} {
		if got := sqlitex.Normalize(shape.Objects[name].SQL); got != sqlitex.Normalize(want) {
			t.Errorf("%s reads %s", name, got)
		}
	}
}

// idx_messages_platform_msg_id keys the messages on their session and then their chat app message id, and covers only the messages that
// have a chat app message id
func TestPlatformMessageIndexKeysSessionAndPlatformID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := declaredDB(t, "file::memory:")
	if got := firstColumn(t, db, `SELECT name FROM pragma_index_info('idx_messages_platform_msg_id') ORDER BY seqno`); !slices.Equal(got,
		[]string{"session_id", "platform_message_id"}) {
		t.Errorf("idx_messages_platform_msg_id keys %v", got)
	}
	var partial int
	if err := db.QueryRowContext(ctx, `SELECT partial FROM pragma_index_list('messages') WHERE name = 'idx_messages_platform_msg_id'`).
		Scan(&partial); err != nil {
		t.Fatal(err)
	}
	if partial != 1 {
		t.Error("idx_messages_platform_msg_id covers every message")
	}
	shape, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := `CREATE INDEX idx_messages_platform_msg_id ON messages(session_id, platform_message_id) WHERE platform_message_id IS NOT NULL`
	if got := sqlitex.Normalize(shape.Objects["idx_messages_platform_msg_id"].SQL); got != sqlitex.Normalize(want) {
		t.Errorf("idx_messages_platform_msg_id reads %s", got)
	}
}

// No trigger reads or writes display_slot. The statement that inserts a row writes the slot once, a later row edit leaves the slot in
// place, and an insert leaves transcript_revision unchanged because no trigger updates the inserted row
func TestNoTriggerWritesTheDisplaySlot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	shape, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, o := range shape.Objects {
		if o.Type == sqlitex.Trigger && strings.Contains(sqlitex.Normalize(o.SQL), "display_slot") {
			t.Errorf("the trigger %s names display_slot", name)
		}
	}
	db := declaredDB(t, "file::memory:")
	exec := execer(t, db)
	exec(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i, content := range []string{"first", "copy"} {
		exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid, display_slot)
			VALUES ('s', 'user', ?, ?, 'u1', (SELECT MIN(id) FROM messages WHERE session_id = 's' AND message_uid = 'u1'))`, content, i+1)
	}
	var revision, stored int64
	if err := db.QueryRowContext(ctx, `SELECT transcript_revision, stored_messages FROM sessions WHERE id = 's'`).Scan(&revision,
		&stored); err != nil {
		t.Fatal(err)
	}
	if revision != 0 || stored != 2 {
		t.Errorf("two inserts leave transcript_revision %d and stored_messages %d, want 0 and 2", revision, stored)
	}
	exec(`UPDATE messages SET content = 'edited', active = 0, compacted = 1, model_only = 1, display_metadata = '{}' WHERE session_id = 's'`)
	rows, err := db.QueryContext(ctx, `SELECT id, display_slot FROM messages WHERE session_id = 's' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var slots []sql.NullInt64
	for rows.Next() {
		var id int64
		var slot sql.NullInt64
		if err := rows.Scan(&id, &slot); err != nil {
			t.Fatal(err)
		}
		ids, slots = append(ids, id), append(slots, slot)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || slots[0].Valid || !slots[1].Valid || slots[1].Int64 != ids[0] {
		t.Errorf("the slots read %v for the rows %v, want NULL and then the first id", slots, ids)
	}
}

// The session list revision moves when a session is added or deleted and when a write changes a listed column. It stays when a write
// changes another column or writes a listed column with its stored value
func TestListRevisionMovesWithListedColumns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if !slices.Equal(listFields, []string{"id", "profile", "source", "surface", "session_key", "display_name", "model", "parent_session_id",
		"relation", "started_at", "ended_at", "end_reason", "message_count", "tool_call_count", "cwd", "git_branch", "git_repo_root", "title",
		"title_source", "archived", "pinned", "hidden", "last_read_at", "handoff_state", "project_id", "owner"}) {
		t.Fatalf("the listed columns are %v", listFields)
	}
	db := declaredDB(t, "file::memory:?_pragma=foreign_keys(0)")
	exec := execer(t, db)
	revision := func() int64 {
		t.Helper()
		var value int64
		err := db.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM state_meta WHERE key = 'sessions_list_revision'`).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	exec(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	want := int64(1)
	if got := revision(); got != want {
		t.Fatalf("revision %d after an insert, want %d", got, want)
	}
	var row int64
	if err := db.QueryRowContext(ctx, `SELECT rowid FROM sessions WHERE id = 's'`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	for _, field := range listFields {
		exec(`UPDATE sessions SET `+field+` = `+field+` WHERE rowid = ?`, row)
		if got := revision(); got != want {
			t.Errorf("revision %d after %s kept its value, want %d", got, field, want)
		}
		exec(`UPDATE sessions SET `+field+` = COALESCE(`+field+` || '-moved', 'moved') WHERE rowid = ?`, row)
		want++
		if got := revision(); got != want {
			t.Errorf("revision %d after %s changed, want %d", got, field, want)
			want = got
		}
	}
	for _, column := range firstColumn(t, db, `SELECT name FROM pragma_table_info('sessions')`) {
		if slices.Contains(listFields, column) {
			continue
		}
		exec(`UPDATE sessions SET "`+column+`" = COALESCE("`+column+`" || '-moved', 'moved') WHERE rowid = ?`, row)
		if got := revision(); got != want {
			t.Errorf("revision %d after %s changed, want %d", got, column, want)
			want = got
		}
	}
	var id string
	if err := db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE rowid = ?`, row).Scan(&id); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hello', 2, 'u1')`, id)
	exec(`UPDATE messages SET content = 'edited' WHERE session_id = ?`, id)
	if got := revision(); got != want {
		t.Errorf("revision %d after a message write, want %d", got, want)
	}
	exec(`DELETE FROM messages WHERE session_id = ?`, id)
	exec(`DELETE FROM sessions WHERE rowid = ?`, row)
	if got := revision(); got != want+1 {
		t.Errorf("revision %d after a delete, want %d", got, want+1)
	}
	for _, name := range listTriggers {
		if got := firstColumn(t, db, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name = ?`, name); len(got) != 1 {
			t.Errorf("the trigger %s is missing", name)
		}
	}
}

// Two usage reports under one key add up, a report under another billing mode makes a separate row, and an empty cost status or cost
// source keeps the stored value. The upsert target is the declared primary key, so SQLite accepts the statement
func TestUsageRowsKeyOnBillingMode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := declaredDB(t, "file::memory:?_pragma=foreign_keys(1)")
	exec := execer(t, db)
	exec(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	record := func(mode, status, source string, input int64) {
		t.Helper()
		exec(usageUpsert, "s", "model-a", "provider-a", "https://a.example", mode, "", 1, input, 2, 0, 0, 0, 0.5, 0.0, status, source, 0, 0, 1.0, 2.0)
	}
	type usageRow struct {
		mode, status, source string
		calls, input         int64
	}
	rows := func() []usageRow {
		t.Helper()
		read, err := db.QueryContext(ctx, `SELECT billing_mode, COALESCE(cost_status, ''), COALESCE(cost_source, ''), api_call_count, input_tokens
			FROM session_model_usage ORDER BY billing_mode`)
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		var out []usageRow
		for read.Next() {
			var r usageRow
			if err := read.Scan(&r.mode, &r.status, &r.source, &r.calls, &r.input); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
		if err := read.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	record("api", "estimated", "table", 10)
	record("api", "", "", 5)
	record("subscription", "included", "plan", 7)
	if got, want := rows(), []usageRow{{"api", "estimated", "table", 2, 15}, {"subscription", "included", "plan", 1, 7}}; !slices.Equal(got,
		want) {
		t.Errorf("the usage rows read %v, want %v", got, want)
	}
	record("api", "actual", "", 1)
	if got := rows(); len(got) != 2 || got[0] != (usageRow{"api", "actual", "table", 3, 16}) {
		t.Errorf("the usage rows read %v after a new cost status", got)
	}
}

// A usage row takes the session billing mode only while the call stays on the session provider and base URL, and a call billed to its
// own provider keeps that provider
func TestUsageRowsTakeTheSessionModeOnTheSessionRoute(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		billed               sessions.BillingRoute
		provider, base, mode string
	}{
		{sessions.BillingRoute{}, "provider-a", "https://a.example", "api"},
		{sessions.BillingRoute{Model: "model-a", HasModel: true, Provider: "provider-a", BaseURL: "https://a.example"}, "provider-a",
			"https://a.example", "api"},
		{sessions.BillingRoute{Provider: "provider-a", BaseURL: "https://a.example", Mode: "plan"}, "provider-a", "https://a.example", "plan"},
		{sessions.BillingRoute{Mode: "plan"}, "provider-a", "https://a.example", "plan"},
		{sessions.BillingRoute{Provider: "provider-b", BaseURL: "https://b.example"}, "provider-b", "https://b.example", ""},
		{sessions.BillingRoute{Provider: "provider-b", BaseURL: "https://b.example", Mode: "plan"}, "provider-b", "https://b.example", "plan"},
		{sessions.BillingRoute{Provider: "provider-a", BaseURL: "https://other.example"}, "provider-a", "https://other.example", ""},
	} {
		provider, base, mode := billedRoute(c.billed, "provider-a", "https://a.example", "api")
		if provider != c.provider || base != c.base || mode != c.mode {
			t.Errorf("%+v bills %s %s %q, want %s %s %q", c.billed, provider, base, mode, c.provider, c.base, c.mode)
		}
	}
}

// The usage writer keeps a main loop call billed on the session route, or billed to no provider, under the session billing mode, and a
// call billed to another provider under an empty mode, so the store keeps two usage rows for the three calls
func TestQueuedUsageKeysOnTheBillingMode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Surface: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := st.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET billing_provider = 'provider-a', billing_base_url = 'https://a.example',
		billing_mode = 'api' WHERE id = ?`, created.GetId()); err != nil {
		t.Fatal(err)
	}
	for _, billed := range []sessions.BillingRoute{{Model: "model-a", HasModel: true, Provider: "provider-a", BaseURL: "https://a.example"},
		{Model: "model-a", HasModel: true}, {Model: "model-a", HasModel: true, Provider: "provider-b", BaseURL: "https://b.example"}} {
		if err := st.QueueUsage(ctx, created.GetId(), sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 3, Output: 1}, Calls: 1,
			CostStatus: "estimated", Route: &billed}); err != nil {
			t.Fatal(err)
		}
	}
	if !st.FlushUsage(ctx, sessions.UsageFlushWait) {
		t.Fatal("the usage writer did not apply the queued calls")
	}
	rows, err := db.QueryContext(ctx, `SELECT billing_provider || ' ' || billing_base_url || ' ' || billing_mode || ' ' || api_call_count || ' ' ||
		input_tokens || ' ' || COALESCE(cost_status, '') FROM session_model_usage WHERE session_id = ? ORDER BY billing_provider`, created.GetId())
	if err != nil {
		t.Fatal(err)
	}
	got, err := collect(rows)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"provider-a https://a.example api 2 6 estimated", "provider-b https://b.example  1 3 estimated"}; !slices.Equal(got,
		want) {
		t.Errorf("the usage rows read %q, want %q", got, want)
	}
}

// A rescue that copies the FTS5 data tables without the index table leaves an index that the store cannot make again. The repair drops
// only the leftover data tables for that index and keeps the data tables for every live index, and the index made again finds the stored
// messages
func TestOrphanSearchTablesAreDroppedForTheirIndexOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	db := declaredDB(t, "file:"+path)
	exec := execer(t, db)
	exec(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i := range 3 {
		exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', ?, ?, ?)`,
			"recovered orphan "+strconv.Itoa(i), i+1, "u"+strconv.Itoa(i))
	}
	family := func(q querier, prefix string) []string {
		t.Helper()
		return firstColumn(t, q, `SELECT rowid || ' ' || type || ' ' || name FROM sqlite_master WHERE name LIKE ? ESCAPE '\' ORDER BY rowid`,
			escapeLike(prefix)+"%")
	}
	trigram, bigram := family(db, trigramIndex.table), family(db, bigramIndex.table)
	if len(trigram) == 0 || len(bigram) == 0 {
		t.Fatal("the trigram and bigram indexes are missing")
	}
	exec(`PRAGMA writable_schema=ON`)
	exec(`DELETE FROM sqlite_master WHERE name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`, wordIndex.table)
	var version int64
	if err := db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	exec(`PRAGMA schema_version=` + strconv.FormatInt(version+1, 10))
	exec(`PRAGMA writable_schema=OFF`)
	db.Close()

	db = openDB(t, "file:"+path)
	shadows := func(q querier) []string {
		t.Helper()
		names := make([]any, len(shadowSuffixes))
		for i, suffix := range shadowSuffixes {
			names[i] = wordIndex.table + "_" + suffix
		}
		return firstColumn(t, q, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(names))+`) ORDER BY name`, names...)
	}
	if left := shadows(db); !slices.Contains(left, "messages_fts_data") || !slices.Contains(left, "messages_fts_config") {
		t.Fatalf("the rescue left %v", left)
	}
	if _, err := db.ExecContext(ctx, ftsBody); err == nil {
		t.Fatal("the word index was made over its leftover tables")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	repaired, err := dropOrphanShadows(ctx, tx, wordIndex.table, trigramIndex.table, bigramIndex.table)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(repaired, []string{wordIndex.table}) {
		t.Errorf("the repair took %v, want only the word index", repaired)
	}
	if left := shadows(tx); len(left) != 0 {
		t.Errorf("the repair left %v", left)
	}
	for _, statement := range []string{ftsBody, `INSERT INTO messages_fts(messages_fts) VALUES ('rebuild')`} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var hits int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'orphan'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits != 3 {
		t.Errorf("the index made again finds %d messages, want 3", hits)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := family(db, trigramIndex.table); !slices.Equal(got, trigram) {
		t.Errorf("the trigram index reads %v after the repair, want %v", got, trigram)
	}
	if got := family(db, bigramIndex.table); !slices.Equal(got, bigram) {
		t.Errorf("the bigram index reads %v after the repair, want %v", got, bigram)
	}
	again, err := dropOrphanShadows(ctx, db, wordIndex.table, trigramIndex.table, bigramIndex.table, "messages_fts_absent")
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("a second repair took %v", again)
	}
}

// storeExec returns a function that runs a statement in one store write and fails the test when the write fails
func storeExec(t *testing.T, st *store) func(query string, args ...any) {
	return func(query string, args ...any) {
		t.Helper()
		if err := st.write(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), query, args...)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

// readCount runs a counting query on the store's database and returns the count
func readCount(t *testing.T, st *store, query string, args ...any) int {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var n int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// indexTriggerCount counts the triggers that keep the search indexes in step
func indexTriggerCount(t *testing.T, st *store) int {
	t.Helper()
	names := make([]any, len(indexTriggers))
	for i, name := range indexTriggers {
		names[i] = name
	}
	return readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (`+marks(len(names))+`)`, names...)
}

// staleStore opens a store with one session and a message, detaches its search indexes the way a write that met index damage does, and
// stores a message while they are detached
func staleStore(t *testing.T) *store {
	t.Helper()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'kept before the damage', 1, 'u0')`)
	// A detach runs inside a write or a search, which hold the gate
	_, done, err := st.writing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("fts5: corruption found in messages_fts")
	if err := st.detach(ctx, cause); err != nil {
		t.Fatalf("the detach failed: %v", err)
	}
	if err := st.detach(ctx, cause); !errors.Is(err, cause) {
		t.Errorf("a second detach gave %v, want the cause back", err)
	}
	done()
	if !st.stale.Load() || readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = ?`, staleKey) != 1 {
		t.Fatal("the detach did not mark the indexes stale")
	}
	if n := indexTriggerCount(t, st); n != 0 {
		t.Fatalf("the detach left %d index triggers", n)
	}
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', 'written while detached', 2, 'u1')`)
	return st
}

// A rescue that copies the FTS5 data tables without the index table leaves an index that a plain open could not make again. The open
// drops the leftover tables of that index only, makes it again, and its backfill finds the stored messages, while the healthy trigram
// index keeps its objects as they were
func TestOpenRepairsOrphanSearchTables(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i := range 3 {
		write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', ?, ?, ?)`, "recovered orphan "+strconv.Itoa(i),
			i+1, "u"+strconv.Itoa(i))
	}
	family := func(q querier, prefix string) []string {
		t.Helper()
		return firstColumn(t, q, `SELECT rowid || ' ' || type || ' ' || name FROM sqlite_master WHERE name LIKE ? ESCAPE '\' ORDER BY rowid`,
			escapeLike(prefix)+"%")
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	trigram, path := family(db, trigramIndex.table), st.path
	done()
	if len(trigram) == 0 {
		t.Fatal("the store made no trigram index")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	raw := openDB(t, "file:"+path)
	exec := execer(t, raw)
	exec(`PRAGMA writable_schema=ON`)
	exec(`DELETE FROM sqlite_master WHERE name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`, wordIndex.table)
	var version int64
	if err := raw.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	exec(`PRAGMA schema_version=` + strconv.FormatInt(version+1, 10))
	exec(`PRAGMA writable_schema=OFF`)
	if n := len(firstColumn(t, raw, `SELECT name FROM sqlite_master WHERE name IN ('messages_fts_data', 'messages_fts_config')`)); n != 2 {
		t.Fatalf("the rescue left %d of the word index data tables, want 2", n)
	}
	raw.Close()

	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
		wordIndex.table); n != 1 {
		t.Fatalf("the open left %d word index tables, want 1", n)
	}
	db, done, err = st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := family(db, trigramIndex.table); !slices.Equal(got, trigram) {
		t.Errorf("the trigram index reads %v after the open, want %v", got, trigram)
	}
	done()
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	if hits := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'orphan'`); hits != 3 {
		t.Errorf("the index made again finds %d messages, want 3", hits)
	}
}

// An open finds the search indexes detached after damage. With no other process holding the file, it makes them again under the rebuild
// lock, clears the stale mark and the deferral record, and the backfill then finds the messages stored while they were detached. Where
// the platform's scan finds other holders, or cannot tell, the open records the deferral and leaves the indexes detached
func TestOpenRebuildsDetachedIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := staleStore(t)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES (?, '{"attempts": 1}')`, deferralKey)
	path := st.path
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	holders := foreignHolders(path)
	stored := func(key string) (string, bool) {
		t.Helper()
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		value, ok, err := meta(ctx, db, key)
		if err != nil {
			t.Fatal(err)
		}
		return value, ok
	}
	if len(holders) > 0 {
		raw, ok := stored(deferralKey)
		var record deferral
		if !ok || json.Unmarshal([]byte(raw), &record) != nil || record.Attempts != 2 || !slices.Equal(record.Holders, holderPIDs(holders)) {
			t.Errorf("the deferral record reads %q, want two deferrals by %v", raw, holderPIDs(holders))
		}
		if _, stale := stored(staleKey); !stale || indexTriggerCount(t, st) != 0 {
			t.Error("a deferred open attached the indexes")
		}
		return
	}
	if _, stale := stored(staleKey); stale {
		t.Error("the open left the indexes marked stale")
	}
	if _, kept := stored(deferralKey); kept {
		t.Error("the open left the deferral record")
	}
	if st.stale.Load() {
		t.Error("the store still takes the indexes for stale")
	}
	if n := indexTriggerCount(t, st); n != len(indexTriggers) {
		t.Errorf("the open made %d index triggers, want %d", n, len(indexTriggers))
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	for word, want := range map[string]int{"detached": 1, "damage": 1} {
		if hits := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); hits != want {
			t.Errorf("the rebuilt index finds %d messages for %q, want %d", hits, word, want)
		}
	}
}

// Before the wait after its last try is over, the background retry leaves detached indexes alone while the same processes hold the file,
// and tries at once when they changed, which rebuilds the indexes and starts the backoff over. A halted file is never tried, and its
// backoff starts over
func TestRetryBackoffResetsWhenTheHoldersChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := staleStore(t)
	r := retry{after: time.Now().Add(retryLongest), interval: retryLongest}
	if attached, err := st.retryStale(ctx, &r); attached || err != nil || r.interval != retryLongest {
		t.Fatalf("a retry inside the backoff gave %v, %v with the wait at %s", attached, err, r.interval)
	}
	if !st.stale.Load() {
		t.Fatal("a retry inside the backoff rebuilt the indexes")
	}
	r.pids = []int{-1}
	attached, err := st.retryStale(ctx, &r)
	if err != nil {
		t.Fatal(err)
	}
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if attached || !slices.Equal(r.pids, holderPIDs(holders)) {
			t.Errorf("a retry held up by %v gave %v and kept %v", holders, attached, r.pids)
		}
	} else {
		if !attached || r.interval != 0 || st.stale.Load() {
			t.Errorf("a retry after the holders changed gave %v with the wait at %s", attached, r.interval)
		}
		if n := indexTriggerCount(t, st); n != len(indexTriggers) {
			t.Errorf("the retry made %d index triggers, want %d", n, len(indexTriggers))
		}
	}
	st.mu.Lock()
	st.halted = errors.New("The file was replaced.")
	st.mu.Unlock()
	r = retry{after: time.Now().Add(time.Hour), interval: 5 * time.Minute, pids: []int{-1}}
	if attached, err := st.retryStale(ctx, &r); attached || err != nil || !r.after.IsZero() || r.interval != 0 {
		t.Errorf("a retry on a halted file gave %v, %v and kept the backoff %v, %s", attached, err, r.after, r.interval)
	}
}

// Each deferral of a rebuild counts onto the stored record the way the upstream record counts: a fresh record at the first, the count
// and the first time kept after it, the holder count starting over when other processes hold the file, the first time held to the
// present, a record that does not read starting over, and waiting turning futile once the same processes kept the rebuild ten times over
// half an hour. Escalation needs three deferrals spanning a minute
func TestDeferralRecordCountsAndTurnsFutile(t *testing.T) {
	t.Parallel()
	stored := func(d deferral) string {
		t.Helper()
		data, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	at := 1000.0
	first := weighDeferral("", []int{4242}, []int{4242}, at)
	if want := (deferral{Attempts: 1, FirstSeen: at, Holders: []int{4242}, HoldersAttempts: 1, HoldersSince: at, LastSeen: at}); !(first.Attempts ==
		want.Attempts && first.FirstSeen == want.FirstSeen && slices.Equal(first.Holders, want.Holders) && first.HoldersAttempts ==
		want.HoldersAttempts && first.HoldersSince == want.HoldersSince && first.LastSeen == want.LastSeen && !first.Futile) {
		t.Fatalf("the first deferral reads %+v, want %+v", first, want)
	}
	if text := stored(first); !strings.HasPrefix(text, `{"attempts":1,"first_seen":1000,"futile":false,"holder_pids":[4242],`) {
		t.Errorf("the record is stored as %s, keys not in sorted order", text)
	}
	if first.escalated() {
		t.Error("one deferral escalated")
	}
	record := first
	for n := 2; n <= futileAttempts; n++ {
		at += futileAfter.Seconds() / float64(futileAttempts-1)
		record = weighDeferral(stored(record), []int{4242}, []int{4242}, at)
		if record.Attempts != int64(n) || record.HoldersAttempts != int64(n) || record.FirstSeen != 1000 || record.HoldersSince != 1000 {
			t.Fatalf("deferral %d reads %+v", n, record)
		}
		if n == escalateAttempts && !record.escalated() {
			t.Errorf("deferral %d over %.0f seconds did not escalate", n, at-1000)
		}
		if want := n == futileAttempts; record.Futile != want {
			t.Errorf("deferral %d reads futile %v, want %v", n, record.Futile, want)
		}
	}
	changed := weighDeferral(stored(record), []int{4242, 5151}, []int{4242, 5151}, at+1)
	if changed.Attempts != futileAttempts+1 || changed.HoldersAttempts != 1 || changed.HoldersSince != at+1 || changed.Futile {
		t.Errorf("a changed set of holders reads %+v", changed)
	}
	if gone := weighDeferral(stored(record), []int{4242}, []int{}, at+1); gone.Futile || gone.Holders == nil || len(gone.Holders) != 0 ||
		gone.HoldersAttempts != futileAttempts+1 {
		t.Errorf("a set of holders that the reap ended reads %+v", gone)
	}
	for raw, want := range map[string]deferral{
		`{"first_seen": 5000, "attempts": 4, "holders_since": 900, "holders_attempts": 2, "holder_pids": [7]}`: {Attempts: 5, FirstSeen: 2000,
			HoldersAttempts: 3, HoldersSince: 900},
		`{"first_seen": -3, "attempts": "6", "holders_since": "950.5", "holders_attempts": true, "holder_pids": [7.0]}`: {Attempts: 7, FirstSeen: 2000,
			HoldersAttempts: 2, HoldersSince: 950.5},
		`{"first_seen": 10, "attempts": "many", "holders_since": 900, "holders_attempts": 2, "holder_pids": [7]}`: {Attempts: 1, FirstSeen: 2000,
			HoldersAttempts: 1, HoldersSince: 2000},
		`{"first_seen": 10, "attempts": null, "holder_pids": [7]}`: {Attempts: 1, FirstSeen: 2000, HoldersAttempts: 1, HoldersSince: 2000},
		`[1, 2]`:     {Attempts: 1, FirstSeen: 2000, HoldersAttempts: 1, HoldersSince: 2000},
		`not json`:   {Attempts: 1, FirstSeen: 2000, HoldersAttempts: 1, HoldersSince: 2000},
		`{"a": NaN}`: {Attempts: 1, FirstSeen: 2000, HoldersAttempts: 1, HoldersSince: 2000},
	} {
		got := weighDeferral(raw, []int{7}, []int{7}, 2000)
		if got.Attempts != want.Attempts || got.FirstSeen != want.FirstSeen || got.HoldersAttempts != want.HoldersAttempts ||
			got.HoldersSince != want.HoldersSince || got.LastSeen != 2000 {
			t.Errorf("%s weighs as %+v, want %+v", raw, got, want)
		}
	}
}

// The drift probe reads a file of the declared layout as current, and names each declared table a file lacks, without changing the file
func TestDriftReasonNamesWhatTheFileLacks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	current := declaredDB(t, "file:"+filepath.Join(dir, "current.db"))
	if reason, err := driftReason(ctx, current); err != nil || reason != "" {
		t.Errorf("a declared file drifts: %q, %v", reason, err)
	}
	bare := openDB(t, "file:"+filepath.Join(dir, "bare.db"))
	reason, err := driftReason(ctx, bare)
	if err != nil || !strings.Contains(reason, "the table sessions is missing") || !strings.Contains(reason, "the table messages is missing") {
		t.Errorf("a file without tables drifts by %q, %v", reason, err)
	}
	if left := firstColumn(t, bare, `SELECT name FROM sqlite_master`); len(left) != 0 {
		t.Errorf("the probe made %v", left)
	}
}

// An opened store holds every table, column, index, trigger, view and virtual table that its schema declares, the key indexes among them,
// and nothing that a later open would add or make again. The drift probe names a declared column that a file lacks and leaves the file
// without it (upstream test_schema_sql_is_source_of_truth and test_probes_fail_on_missing_column)
func TestOpenedStoreHoldsTheDeclaredLayout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	want, err := declare(ctx, st.indexedKeys()...)
	if err != nil {
		t.Fatal(err)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := sqlitex.Inspect(ctx, db, want)
	if err != nil || len(plan.Missing)+len(plan.Added)+len(plan.Dropped) > 0 {
		t.Errorf("the opened store lacks %v and %v and holds %v to make again: %v", plan.Missing, plan.Added, plan.Dropped, err)
	}
	have, err := sqlitex.Read(ctx, db)
	done()
	if err != nil {
		t.Fatal(err)
	}
	for name, o := range want.Objects {
		if _, ok := have.Objects[name]; !ok {
			t.Errorf("the opened store lacks the %s %s", o.Type, name)
		}
	}
	narrow := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "narrow.db"))
	execer(t, narrow)(`ALTER TABLE sessions DROP COLUMN pricing_version`)
	if reason, err := driftReason(ctx, narrow); err != nil || reason != "the column sessions.pricing_version is missing" {
		t.Errorf("a file without sessions.pricing_version drifts by %q, %v", reason, err)
	}
	if left := firstColumn(t, narrow, `SELECT name FROM pragma_table_info('sessions') WHERE name = 'pricing_version'`); len(left) != 0 {
		t.Errorf("the probe added %v", left)
	}
}

// The rebuild lock lets one holder at a time rebuild. A holder in this process is never waited for, and a lock that was let go is taken
func TestAdmissionLetsOneRebuildAtATime(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	release, held, _, err := fsx.LockRecorded(t.Context(), path+rebuildLock, 0)
	if err != nil || !held {
		t.Fatalf("the lock was not taken: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, admitted := admission(ctx, path, rebuildWait); admitted {
		t.Error("a second rebuild was admitted while this process holds the lock")
	}
	if ctx.Err() != nil {
		t.Error("the admission waited for a lock this process holds")
	}
	release()
	again, admitted := admission(t.Context(), path, retryWait)
	if !admitted {
		t.Fatal("the lock that was let go was not taken")
	}
	if _, twice := admission(t.Context(), path, retryWait); twice {
		t.Error("two rebuilds were admitted at once")
	}
	again()
	last, admitted := admission(t.Context(), path, retryWait)
	if !admitted {
		t.Fatal("the lock was not taken after its release")
	}
	last()
}

// The merge after writes lowers each index's merge threshold to two segments, which the index keeps, runs at least one and at most the
// cap of merge commands on each index table the file has, passes over an index whose table is gone, and leaves the index finding every
// message. Counts that are not above zero are refused
func TestMergeLowersTheThresholdAndBoundsEachIndex(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i := range 6 {
		write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', ?, ?, ?)`, "segment "+strconv.Itoa(i), i+1,
			"m"+strconv.Itoa(i))
	}
	// The merge and the drop write, so they run on the writer connection, as the merge after writes does
	db, done, err := st.writing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, counts := range [][2]int{{0, mergeCommands}, {mergePages, 0}, {-1, 1}} {
		if _, err := mergeIndexes(ctx, db, counts[0], counts[1]); err == nil {
			t.Errorf("a merge of %d pages and %d commands was not refused", counts[0], counts[1])
		}
	}
	if err := trigramIndex.drop(ctx, db); err != nil {
		t.Fatal(err)
	}
	present := []index{wordIndex, bigramIndex}
	ran, err := mergeIndexes(ctx, db, 37, mergeCommands)
	if err != nil {
		t.Fatal(err)
	}
	if ran < len(present) || ran > len(present)*mergeCommands {
		t.Errorf("the merge ran %d commands, want between %d and %d", ran, len(present), len(present)*mergeCommands)
	}
	for _, i := range present {
		var lowered int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+i.table+`_config WHERE k = 'usermerge' AND v = 2`).Scan(&lowered); err != nil ||
			lowered != 1 {
			t.Errorf("%s keeps no merge threshold of two: %v", i.table, err)
		}
	}
	var hits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'segment'`).Scan(&hits); err != nil || hits != 6 {
		t.Errorf("the merged index finds %d messages, want 6: %v", hits, err)
	}
}
