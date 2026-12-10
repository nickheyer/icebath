package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// trashOf returns trash table names in ascending order.
func trashOf(t *testing.T, st *store) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	tables, err := trashTables(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	return tables
}

// virtualTables counts virtual tables named name in sqlite_master.
func virtualTables(t *testing.T, st *store, name string) int {
	t.Helper()
	return readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`, name)
}

// reindex detaches old FTS tables into trash tables, recreates empty indexes for backfill, and tearDown clears all trash and markers.
func TestRebuildTakesTheIndexesOutAsTrashThatTheClearingDrops(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	f.rows("lex", 1, lexicon)
	queries := []string{"quick", "needle", "toolbody"}
	before := answers(f, queries...)
	if err := f.st.reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	trash := trashOf(t, f.st)
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		for _, suffix := range []string{"data", "idx", "docsize", "config"} {
			if !slices.ContainsFunc(trash, func(name string) bool { return strings.HasSuffix(name, "_"+i.table+"_"+suffix) }) {
				t.Errorf("missing trash table for %s_%s in %v", i.table, suffix, trash)
			}
		}
		if n := virtualTables(t, f.st, i.table); n != 1 {
			t.Errorf("virtual table count for %s = %d, want 1", i.table, n)
		}
	}
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	sameAnswers(t, "after backfill alongside trash", answers(f, queries...), before)

	var told []trashProgress
	if err := f.st.tearDown(t.Context(), false, func(at trashProgress, _ bool) { told = append(told, at) }); err != nil {
		t.Fatal(err)
	}
	if left := trashOf(t, f.st); len(left) != 0 {
		t.Fatalf("remaining trash tables: %v", left)
	}
	last := map[string]trashProgress{}
	for _, at := range told {
		last[at.table] = at
	}
	if len(last) != len(trash) {
		t.Fatalf("reported %d trash tables, want %d (%v)", len(last), len(trash), trash)
	}
	for place, table := range trash {
		if at := last[table]; at.place != place+1 || at.tables != len(trash) || at.cleared != at.total {
			t.Errorf("final progress for %s = (%d/%d, %d/%d rows), want (%d/%d, all rows)", table, at.place,
				at.tables, at.cleared, at.total, place+1, len(trash))
		}
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM state_meta WHERE key LIKE 'fts\_teardown\_%' ESCAPE '\'`); n != 0 {
		t.Errorf("remaining teardown markers: %d", n)
	}
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		storeExec(t, f.st)(`INSERT INTO ` + i.table + `(` + i.table + `, rank) VALUES ('integrity-check', 1)`)
	}
	sameAnswers(t, "after teardown", answers(f, queries...), before)
}

// clearTrash deletes up to rows rows per chunk using the integer primary key marker across gaps, or LIMIT for composite keys, dropping
// empty tables and clearing markers.
func TestClearTrashClearsByRowsPastItsMarker(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	data := "fts_trash_a_messages_fts_data"
	write(`CREATE TABLE ` + data + ` (id INTEGER PRIMARY KEY, block BLOB)`)
	for _, id := range []int{1, 2, 3, 1000, 1001, 5000000} {
		write(`INSERT INTO `+data+` (id) VALUES (?)`, id)
	}
	words := "fts_trash_b_messages_fts_idx"
	write(`CREATE TABLE ` + words + ` (segid, term, pgno, PRIMARY KEY (segid, term)) WITHOUT ROWID`)
	for i := range 3 {
		write(`INSERT INTO `+words+` VALUES (1, ?, 0)`, "term"+strconv.Itoa(i))
	}
	marked := func(mark string) bool {
		return readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = ? AND value = ?`, teardownMarker(data), mark) == 1
	}
	for _, c := range []struct {
		deleted int64
		mark    string
		left    int
	}{{4, "1000", 2}, {2, "5000000", 0}} {
		more, deleted, err := st.clearTrash(t.Context(), 4)
		if err != nil || !more || deleted != c.deleted {
			t.Fatalf("clearTrash(4) = (more=%v deleted=%d err=%v), want deleted=%d", more, deleted, err, c.deleted)
		}
		if !marked(c.mark) {
			t.Errorf("marker != %s after chunk", c.mark)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM `+data); n != c.left {
			t.Errorf("remaining rows = %d, want %d", n, c.left)
		}
	}
	if more, deleted, err := st.clearTrash(t.Context(), 4); err != nil || !more || deleted != 0 {
		t.Fatalf("drop chunk = (more=%v deleted=%d err=%v)", more, deleted, err)
	}
	if trash := trashOf(t, st); !slices.Equal(trash, []string{words}) {
		t.Errorf("remaining trash = %v, want [%s]", trash, words)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = ?`, teardownMarker(data)); n != 0 {
		t.Error("marker remained after table drop")
	}
	for _, want := range []int64{2, 1, 0} {
		if more, deleted, err := st.clearTrash(t.Context(), 2); err != nil || !more || deleted != want {
			t.Fatalf("composite key chunk = (more=%v deleted=%d err=%v), want deleted=%d", more, deleted, err, want)
		}
	}
	if more, _, err := st.clearTrash(t.Context(), 2); err != nil || more {
		t.Fatalf("empty trash clearTrash = (more=%v err=%v), want false", more, err)
	}
}

// trashChanged detaches modified FTS indexes and their triggers/views while leaving matching indexes intact.
func TestTrashChangedTakesOutAChangedIndexBeforeTheReconcile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 3)
	want, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	changed := want.Objects[wordIndex.table]
	changed.SQL = "CREATE VIRTUAL TABLE messages_fts USING fts5(content)"
	want.Objects[wordIndex.table] = changed
	if err := st.write(ctx, func(tx *sql.Tx) error { return trashChanged(ctx, tx, want) }); err != nil {
		t.Fatal(err)
	}
	if n := virtualTables(t, st, wordIndex.table); n != 0 {
		t.Errorf("modified word index still exists (%d)", n)
	}
	names := wordIndex.triggerNames()
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE name IN (?, ?, ?, ?)`, wordIndex.source, names[0], names[1], names[2]); n != 0 {
		t.Errorf("modified word index left %d view/triggers", n)
	}
	if n := virtualTables(t, st, trigramIndex.table); n != 1 {
		t.Errorf("unchanged trigram index count = %d, want 1", n)
	}
	trash := trashOf(t, st)
	if !slices.ContainsFunc(trash, func(name string) bool { return strings.HasSuffix(name, "_messages_fts_data") }) ||
		slices.ContainsFunc(trash, func(name string) bool { return strings.Contains(name, trigramIndex.table) }) {
		t.Errorf("trash = %v, want only word index shadow tables", trash)
	}
}

// Backfill chunks count actual messages rather than id spans, so deleted-row id gaps do not shrink a chunk.
func TestChunkCoversRowsAcrossIdGaps(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("kept", "cli", searchStart)
	f.session("gone", "cli", searchStart)
	var kept []int64
	for i := range 3 {
		kept = append(kept, f.add("kept", searchRow{role: "user", content: "early row", at: searchStart + float64(i)}))
	}
	for i := range 50 {
		f.add("gone", searchRow{role: "user", content: "gone row", at: searchStart + 10 + float64(i)})
	}
	for i := range 3 {
		kept = append(kept, f.add("kept", searchRow{role: "user", content: "late row", at: searchStart + 100 + float64(i)}))
	}
	storeExec(t, f.st)(`DELETE FROM messages WHERE session_id = 'gone'`)
	if err := f.st.reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		done             bool
		indexed, covered int64
	}{{false, kept[3], 4}, {true, kept[5], 2}} {
		done, indexed, total, covered, err := f.st.chunk(t.Context(), wordIndex, 4)
		if err != nil {
			t.Fatal(err)
		}
		if done != want.done || indexed != want.indexed || covered != want.covered || total != kept[5] {
			t.Errorf("chunk(4) = (done=%v indexed=%d/%d covered=%d), want (%v, %d/%d, %d)", done, indexed, total, covered,
				want.done, want.indexed, kept[5], want.covered)
		}
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != len(kept) {
		t.Errorf("indexed message count = %d, want %d", n, len(kept))
	}
}
