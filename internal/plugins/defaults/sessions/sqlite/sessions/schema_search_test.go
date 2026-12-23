package sessions

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// The word index truncates tool messages at sessions.ToolContentPrefix while indexing all other roles completely.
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
		t.Errorf("tool content indexed length = %d, want %d", got, sessions.ToolContentPrefix)
	}
	if got := readCount(t, st, `SELECT length(content) FROM messages_fts_src WHERE id = (SELECT id FROM messages WHERE message_uid = 'prefix-user')`); got != len(long) {
		t.Errorf("user content indexed length = %d, want %d", got, len(long))
	}
	for word, want := range map[string]int{"headword": 2, "tailword": 1} {
		if got := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); got != want {
			t.Errorf("word index hits for %q = %d, want %d", word, got, want)
		}
	}
}

// indexedRowIDs returns message IDs present in table_docsize in ascending order.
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

// Each search index owns disjoint views, virtual tables, and triggers matching its drop and detach metadata.
func TestEachSearchIndexMakesTheObjectsItIsDroppedBy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if err := registerFunctions(); err != nil {
		t.Fatal(err)
	}
	indexes := []index{wordIndex, trigramIndex, bigramIndex}
	for n, i := range indexes {
		if searchFragments()[n] != i.body()+i.triggers() {
			t.Errorf("search fragment %d does not match %s body+triggers", n, i.table)
		}
	}
	tables, err := sqlitex.Declare(ctx, tableFragments()...)
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]string{}
	var triggers []string
	for _, i := range indexes {
		shape, err := sqlitex.Declare(ctx, append(slices.Clone(tableFragments()), i.body()+i.triggers())...)
		if err != nil {
			t.Fatalf("%s failed to declare: %v", i.table, err)
		}
		made := map[string][]string{}
		for name, o := range shape.Objects {
			if _, before := tables.Objects[name]; before {
				continue
			}
			made[o.Type] = append(made[o.Type], name)
			if !i.owns(name) {
				t.Errorf("%s created unowned %s %s", i.table, o.Type, name)
			}
			if owner, taken := owners[name]; taken {
				t.Errorf("%s and %s both created %s", owner, i.table, name)
			}
			owners[name] = i.table
		}
		for kind, want := range map[string][]string{sqlitex.Trigger: i.triggerNames(), sqlitex.View: {i.source}, sqlitex.Virtual: {i.table}} {
			if got, sorted := slices.Sorted(slices.Values(made[kind])), slices.Sorted(slices.Values(want)); !slices.Equal(got, sorted) {
				t.Errorf("%s %s objects = %v, want %v", i.table, kind, got, sorted)
			}
		}
		triggers = append(triggers, i.triggerNames()...)
	}
	if !slices.Equal(indexTriggers(), triggers) {
		t.Errorf("indexTriggers = %v, want %v", indexTriggers(), triggers)
	}
}

// The trigram index excludes tool messages and cron/subagent sessions across inserts, updates, rebuilds, backfills, and deletes.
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
				t.Errorf("%s: %s row IDs = %v, want %v", stage, table, got, want)
			}
			write(`INSERT INTO ` + table + `(` + table + `, rank) VALUES ('integrity-check', 1)`)
		}
	}
	check("after inserts")
	for _, name := range []string{"cron", "subagent"} {
		write(`UPDATE messages SET content = ? WHERE id = ?`, "改写后的内容 "+name, rows[name])
	}
	check("after updates")
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		write(`INSERT INTO ` + i.table + `(` + i.table + `) VALUES ('rebuild')`)
	}
	check("after rebuild")
	if err := st.reindex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	check("after backfill")
	write(`DELETE FROM messages WHERE id IN (?, ?)`, rows["cron"], rows["subagent"])
	check("after deletes", "cron", "subagent")
}

// messages_fts_trigram_source updates the trigram index when a session source enters or leaves surface.Unsearched, deferring unbackfilled rows.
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
			t.Errorf("%s: trigram row IDs = %v, want %v", stage, got, want)
		}
		write(`INSERT INTO messages_fts_trigram(messages_fts_trigram, rank) VALUES ('integrity-check', 1)`)
	}
	check("before stamp", []int64{row})
	if err := st.write(ctx, func(tx *sql.Tx) error { return stampSource(ctx, tx, "stamped", "cron") }); err != nil {
		t.Fatal(err)
	}
	check("after stamping cron", nil)
	if hits, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: "交付状态正常", Unlimited: true}); err != nil || st.stale.Load() {
		t.Fatalf("search after stamp = %v, %v, stale=%v", hits, err, st.stale.Load())
	}
	write(`UPDATE sessions SET source = 'cli' WHERE id = 'stamped'`)
	check("after restoring cli", []int64{row})
	write(`UPDATE sessions SET source = 'telegram' WHERE id = 'stamped'`)
	check("after switching to telegram", []int64{row})
	write(`UPDATE sessions SET source = 'subagent' WHERE id = 'stamped'`)
	check("after switching to subagent", nil)
	markBackfill(t, st, trigramBackfill, row, 0)
	write(`UPDATE sessions SET source = 'cli' WHERE id = 'stamped'`)
	if got := indexedRowIDs(t, st, trigramIndex.table); len(got) != 0 {
		t.Errorf("source update indexed unbackfilled row %v", got)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	check("after backfill", []int64{row})
}

// Reopening repairs a missing trigram source trigger by recreating the trigram index once, without rebuilding when triggers are present.
func TestOpenRemakesTheTrigramIndexOnceForAMissingTrigger(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('repair', 'default', 'unknown', 1)`)
	write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('repair', 'user', '交付状态正常', 1, 'repair-user')`)
	row := int64(readCount(t, st, `SELECT id FROM messages WHERE message_uid = 'repair-user'`))
	if got := indexedRowIDs(t, st, trigramIndex.table); !slices.Equal(got, []int64{row}) {
		t.Fatalf("trigram row IDs = %v, want [%d]", got, row)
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
		t.Fatalf("source trigger count = %d, want 1", n)
	}
	if err := st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := indexedRowIDs(t, st, trigramIndex.table); len(got) != 0 {
		t.Errorf("rebuilt trigram index retained cron rows %v", got)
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
		t.Fatalf("idx_changes_at count = %d, want 1", n)
	}
	if got := family(); !slices.Equal(got, before) {
		t.Errorf("trigram index objects changed after unrelated repair: %v, want %v", got, before)
	}
}

// Word, trigram, and bigram indexes enforce tool-output truncation and exclusion across role updates, edits, rebuilds, and deletes.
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
				t.Errorf("%s: word index hits for %q = %d, want %d", stage, word, got, want)
			}
		}
		for _, i := range []index{trigramIndex, bigramIndex} {
			if got := indexedRowIDs(t, st, i.table); !slices.Equal(got, eastAsian) {
				t.Errorf("%s: %s row IDs = %v, want %v", stage, i.table, got, eastAsian)
			}
		}
		for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
			write(`INSERT INTO ` + i.table + `(` + i.table + `, rank) VALUES ('integrity-check', 1)`)
		}
	}
	check("tool row", 1, 0, nil)
	write(`UPDATE messages SET role = 'user' WHERE id = ?`, row)
	check("tool converted to user", 1, 1, []int64{row})
	write(`UPDATE messages SET role = 'tool' WHERE id = ?`, row)
	check("user converted to tool", 1, 0, nil)
	write(`UPDATE messages SET content = ? WHERE id = ?`, long+" lastword", row)
	check("edited tool row", 1, 0, nil)
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		write(`INSERT INTO ` + i.table + `(` + i.table + `) VALUES ('rebuild')`)
	}
	check("after rebuild", 1, 0, nil)
	write(`DELETE FROM messages WHERE id = ?`, row)
	check("after delete", 0, 0, nil)
}
