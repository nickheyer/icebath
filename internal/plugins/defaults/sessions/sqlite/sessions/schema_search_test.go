package sessions

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The word index covers a tool result up to the host's ToolContentPrefix characters and every other message whole, so the store and
// the host name one limit: a word past the limit of a tool result is in the index only for the message that is not a tool result
func TestWordIndexKeepsTheHostToolPrefix(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	session := authoritySession(t, st)
	long := "headword " + strings.Repeat("x ", sessions.ToolContentPrefix) + "tailword"
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'tool', ?, 1, 'prefix-tool')`,
		session, long)
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', ?, 2, 'prefix-user')`,
		session, long)
	if got := readCount(t, st, `SELECT length(content) FROM messages_fts_src WHERE id = (SELECT id FROM messages WHERE message_uid = 'prefix-tool')`); got != sessions.ToolContentPrefix {
		t.Errorf("the index reads %d characters of a tool result, want the host's %d", got, sessions.ToolContentPrefix)
	}
	if got := readCount(t, st, `SELECT length(content) FROM messages_fts_src WHERE id = (SELECT id FROM messages WHERE message_uid = 'prefix-user')`); got != len(long) {
		t.Errorf("the index reads %d characters of a user message, want all %d", got, len(long))
	}
	for word, want := range map[string]int{"headword": 2, "tailword": 1} {
		if got := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); got != want {
			t.Errorf("the word index finds %q in %d messages, want %d", word, got, want)
		}
	}
}

// indexedRowIDs returns the ids of the messages that the search index table holds, in id order
func indexedRowIDs(t *testing.T, st *store, table string) []int64 {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(t.Context(), `SELECT id FROM `+table+`_docsize ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// Each search index makes exactly the view, the table and the triggers that its drop, its detach and its owner check name, the trigram
// source trigger among them, and no object of one index belongs to another, so a trigger renamed or added in the DDL fails here before a
// detach leaves it in place. The declared search fragments are the statements that each index makes again (upstream
// test_fts_trigger_subsets_match_the_ddl)
func TestEachSearchIndexMakesTheObjectsItIsDroppedBy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	indexes := []index{wordIndex, trigramIndex, bigramIndex}
	for n, i := range indexes {
		if searchFragments[n] != i.body+i.triggers {
			t.Errorf("the declared search fragment %d is not the statements that %s makes again", n, i.table)
		}
	}
	tables, err := sqlitex.Declare(ctx, tableFragments...)
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	var triggers []string
	for _, i := range indexes {
		shape, err := sqlitex.Declare(ctx, append(slices.Clone(tableFragments), i.body+i.triggers)...)
		if err != nil {
			t.Fatalf("%s does not declare: %v", i.table, err)
		}
		made := map[string][]string{}
		for name, o := range shape.Objects {
			if _, before := tables.Objects[name]; before {
				continue
			}
			made[o.Type] = append(made[o.Type], name)
			if !i.owns(name) {
				t.Errorf("%s makes the %s %s, which its drop leaves in place", i.table, o.Type, name)
			}
			if owner, taken := owners[name]; taken {
				t.Errorf("%s and %s both make %s", owner, i.table, name)
			}
			owners[name] = i.table
		}
		for kind, want := range map[string][]string{sqlitex.Trigger: i.triggerNames(), sqlitex.View: {i.source}, sqlitex.Virtual: {i.table}} {
			if got, sorted := slices.Sorted(slices.Values(made[kind])), slices.Sorted(slices.Values(want)); !slices.Equal(got, sorted) {
				t.Errorf("%s makes the %s objects %v, want %v", i.table, kind, got, sorted)
			}
		}
		triggers = append(triggers, i.triggerNames()...)
	}
	if !slices.Equal(indexTriggers, triggers) {
		t.Errorf("the index triggers are %v, want %v", indexTriggers, triggers)
	}
}

// The trigram index holds the conversation rows that are not tool results and leaves out the rows of cron and subagent sessions, which the
// word index and the bigram index hold. An edit and a delete of a row it leaves out keep every index whole by the strict check, and neither
// a rebuild from the stored rows nor the backfill after the store makes the indexes again brings those rows in (upstream
// test_fts_trigram_cron_exclusion and test_fts_trigram_subagent_exclusion)
func TestTrigramIndexLeavesOutCronAndSubagentRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	rows := map[string]int64{}
	add := func(name, session, role, content string) {
		t.Helper()
		write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, ?, ?, 1, ?)`, session, role, content,
			"trigram-"+name)
		rows[name] = int64(readCount(t, st, `SELECT id FROM messages WHERE message_uid = ?`, "trigram-"+name))
	}
	for _, source := range []string{"cli", "telegram", "cron", "subagent"} {
		write(`INSERT INTO sessions (id, profile, source, started_at) VALUES (?, 'default', ?, 1)`, "trigram-"+source, source)
		add(source, "trigram-"+source, "user", "交付状态正常 "+source+"word")
	}
	add("tool", "trigram-cli", "tool", "工具输出内容")
	check := func(stage string, gone ...string) {
		t.Helper()
		held := func(names ...string) []int64 {
			var ids []int64
			for _, name := range names {
				if !slices.Contains(gone, name) {
					ids = append(ids, rows[name])
				}
			}
			return ids
		}
		for table, want := range map[string][]int64{wordIndex.table: held("cli", "telegram", "cron", "subagent", "tool"),
			trigramIndex.table: held("cli", "telegram"), bigramIndex.table: held("cli", "telegram", "cron", "subagent")} {
			if got := indexedRowIDs(t, st, table); !slices.Equal(got, want) {
				t.Errorf("%s, %s holds %v, want %v", stage, table, got, want)
			}
			write(`INSERT INTO ` + table + `(` + table + `, rank) VALUES ('integrity-check', 1)`)
		}
	}
	check("after the inserts")
	for _, name := range []string{"cron", "subagent"} {
		write(`UPDATE messages SET content = ? WHERE id = ?`, "改写后的内容 "+name, rows[name])
	}
	check("after the edits")
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		write(`INSERT INTO ` + i.table + `(` + i.table + `) VALUES ('rebuild')`)
	}
	check("after a rebuild")
	if err := st.reindex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	check("after the backfill")
	write(`DELETE FROM messages WHERE id IN (?, ?)`, rows["cron"], rows["subagent"])
	check("after the deletes", "cron", "subagent")
}

// A session whose source moves into or out of the sources the trigram index leaves out moves its rows with it, as the view then reads them:
// a session without a source that a usage report stamps as a cron session leaves the index, one that becomes a conversation again enters
// it, and a move between two indexed sources leaves the index as it is. The strict check holds after each move, and a search of the words
// the index held never meets a row it no longer reads, so the store never takes the index for damaged. A row a pending backfill has yet to
// reach is left to the backfill
func TestTrigramIndexFollowsTheSourceOfASession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('stamped', 'default', 'unknown', 1)`)
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('stamped', 'user', '交付状态正常', 1, 'stamped-user')`)
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('stamped', 'tool', '工具输出内容', 2, 'stamped-tool')`)
	row := int64(readCount(t, st, `SELECT id FROM messages WHERE message_uid = 'stamped-user'`))
	check := func(stage string, want []int64) {
		t.Helper()
		if got := indexedRowIDs(t, st, trigramIndex.table); !slices.Equal(got, want) {
			t.Errorf("%s, the trigram index holds %v, want %v", stage, got, want)
		}
		write(`INSERT INTO messages_fts_trigram(messages_fts_trigram, rank) VALUES ('integrity-check', 1)`)
	}
	check("before the stamp", []int64{row})
	if err := st.write(ctx, func(tx *sql.Tx) error { return stampSource(ctx, tx, "stamped", "cron") }); err != nil {
		t.Fatal(err)
	}
	check("once a usage report made it a cron session", nil)
	if hits, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: "交付状态正常", Unlimited: true}); err != nil || st.stale.Load() {
		t.Fatalf("the search after the stamp gave %v, %v with the indexes set aside %v", hits, err, st.stale.Load())
	}
	write(`UPDATE sessions SET source = 'cli' WHERE id = 'stamped'`)
	check("once it is a conversation again", []int64{row})
	write(`UPDATE sessions SET source = 'telegram' WHERE id = 'stamped'`)
	check("after a move between two indexed sources", []int64{row})
	write(`UPDATE sessions SET source = 'subagent' WHERE id = 'stamped'`)
	check("once it is a subagent session", nil)
	markBackfill(t, st, trigramBackfill, row, 0)
	write(`UPDATE sessions SET source = 'cli' WHERE id = 'stamped'`)
	if got := indexedRowIDs(t, st, trigramIndex.table); len(got) != 0 {
		t.Errorf("the move indexed %v, which the pending backfill has yet to reach", got)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	check("once the backfill reached the row", []int64{row})
}

// An open that finds the trigram index without its source trigger makes the index again from the stored messages, because the index
// missed what was written while the trigger was gone, here a session that became a cron session. A later open that writes for another
// reason finds every trigram trigger and leaves the index as it is (upstream
// test_missing_trigram_trigger_still_repairs_where_the_tokenizer_exists)
func TestOpenRemakesTheTrigramIndexOnceForAMissingTrigger(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('repair', 'default', 'unknown', 1)`)
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('repair', 'user', '交付状态正常', 1, 'repair-user')`)
	row := int64(readCount(t, st, `SELECT id FROM messages WHERE message_uid = 'repair-user'`))
	if got := indexedRowIDs(t, st, trigramIndex.table); !slices.Equal(got, []int64{row}) {
		t.Fatalf("the trigram index holds %v, want %v", got, []int64{row})
	}
	reopen := func(statements ...string) {
		t.Helper()
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		raw := openDB(t, "file:"+st.path)
		for _, statement := range statements {
			execer(t, raw)(statement)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reopen(`DROP TRIGGER `+trigramSourceTrigger, `UPDATE sessions SET source = 'cron' WHERE id = 'repair'`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigramSourceTrigger); n != 1 {
		t.Fatalf("the open left %d source triggers, want 1", n)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := indexedRowIDs(t, st, trigramIndex.table); len(got) != 0 {
		t.Errorf("the remade trigram index holds %v of a cron session", got)
	}
	write(`INSERT INTO messages_fts_trigram(messages_fts_trigram, rank) VALUES ('integrity-check', 1)`)
	family := func() []string {
		t.Helper()
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		return firstColumn(t, db, `SELECT rowid || ' ' || type || ' ' || name FROM sqlite_master WHERE name LIKE ? ESCAPE '\' ORDER BY rowid`,
			escapeLike(trigramIndex.table)+"%")
	}
	before := family()
	reopen(`DROP INDEX idx_changes_at`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_changes_at'`); n != 1 {
		t.Fatalf("the open left %d change indexes, want 1", n)
	}
	if got := family(); !slices.Equal(got, before) {
		t.Errorf("an open that made idx_changes_at again reads the trigram index as %v, want %v", got, before)
	}
}

// The word index holds a tool result up to the host's ToolContentPrefix and every other row whole through every change of the row: a tool
// result that becomes a user message is indexed whole, a user message that becomes a tool result is cut again, and an edit, a rebuild from
// the stored rows and a delete each keep every index whole by the strict check. The trigram and bigram indexes take the row in as it stops
// being a tool result and leave it out again as it becomes one (upstream test_fts_tool_write_bounds and
// test_strict_integrity_probe_survives_tool_row_churn)
func TestWordIndexBoundsToolRowsThroughEveryChange(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('bounds', 'default', 'cli', 1)`)
	long := "headword " + strings.Repeat("x ", sessions.ToolContentPrefix) + "tailword"
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('bounds', 'tool', ?, 1, 'bounds-tool')`, long)
	row := int64(readCount(t, st, `SELECT id FROM messages WHERE message_uid = 'bounds-tool'`))
	check := func(stage string, head, tail int, eastAsian []int64) {
		t.Helper()
		for word, want := range map[string]int{"headword": head, "tailword": tail} {
			if got := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); got != want {
				t.Errorf("%s, the word index finds %q in %d rows, want %d", stage, word, got, want)
			}
		}
		for _, i := range []index{trigramIndex, bigramIndex} {
			if got := indexedRowIDs(t, st, i.table); !slices.Equal(got, eastAsian) {
				t.Errorf("%s, %s holds %v, want %v", stage, i.table, got, eastAsian)
			}
		}
		for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
			write(`INSERT INTO ` + i.table + `(` + i.table + `, rank) VALUES ('integrity-check', 1)`)
		}
	}
	check("a tool result", 1, 0, nil)
	write(`UPDATE messages SET role = 'user' WHERE id = ?`, row)
	check("a tool result made a user message", 1, 1, []int64{row})
	write(`UPDATE messages SET role = 'tool' WHERE id = ?`, row)
	check("a user message made a tool result", 1, 0, nil)
	write(`UPDATE messages SET content = ? WHERE id = ?`, long+" lastword", row)
	check("an edited tool result", 1, 0, nil)
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		write(`INSERT INTO ` + i.table + `(` + i.table + `) VALUES ('rebuild')`)
	}
	check("after a rebuild", 1, 0, nil)
	write(`DELETE FROM messages WHERE id = ?`, row)
	check("after the delete", 0, 0, nil)
}
