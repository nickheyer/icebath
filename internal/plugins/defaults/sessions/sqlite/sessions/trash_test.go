package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// trashOf lists the trash tables of the store in name order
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

// virtualTables counts the index tables of the name the catalog lists as virtual tables
func virtualTables(t *testing.T, st *store, name string) int {
	t.Helper()
	return readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`, name)
}

// A rebuild takes the search indexes out in place of dropping them: each index table leaves the catalog, its data tables stay behind as
// trash, and the indexes are made again, empty, with their triggers, so the fill indexes every message again and every search answers as
// before. Clearing the trash in the foreground then tells each table in its turn up to all of its rows, drops every trash table with its
// marker, and leaves indexes that pass their check (upstream test_fts_optimize_progress.py, teardown rows)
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
				t.Errorf("the rebuild left no trash table for %s_%s among %v", i.table, suffix, trash)
			}
		}
		if n := virtualTables(t, f.st, i.table); n != 1 {
			t.Errorf("the rebuild left %d index tables of %s, want 1", n, i.table)
		}
	}
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	sameAnswers(t, "once the backfill is done beside the trash", answers(f, queries...), before)

	var told []trashProgress
	if err := f.st.tearDown(t.Context(), false, func(at trashProgress, _ bool) { told = append(told, at) }); err != nil {
		t.Fatal(err)
	}
	if left := trashOf(t, f.st); len(left) != 0 {
		t.Fatalf("the clearing left %v", left)
	}
	last := map[string]trashProgress{}
	for _, at := range told {
		last[at.table] = at
	}
	if len(last) != len(trash) {
		t.Fatalf("the clearing told %d tables, want the %d of %v", len(last), len(trash), trash)
	}
	for place, table := range trash {
		if at := last[table]; at.place != place+1 || at.tables != len(trash) || at.cleared != at.total {
			t.Errorf("the clearing last told %s as table %d of %d with %d of %d rows, want table %d of %d with every row", table, at.place,
				at.tables, at.cleared, at.total, place+1, len(trash))
		}
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM state_meta WHERE key LIKE 'fts\_teardown\_%' ESCAPE '\'`); n != 0 {
		t.Errorf("the clearing left %d markers", n)
	}
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		storeExec(t, f.st)(`INSERT INTO ` + i.table + `(` + i.table + `, rank) VALUES ('integrity-check', 1)`)
	}
	sameAnswers(t, "after the clearing", answers(f, queries...), before)
}

// The clearing of a trash table whose key is one integer column deletes the next rows rows past its marker, never a span of keys, so a gap
// in the keys neither shrinks a chunk nor stretches it, and moves the marker in the same write. Once the table is empty it drops the table
// with its marker. A table with a composite key loses its first rows rows in each chunk and is dropped once empty, and with no trash left
// the clearing reports that nothing is left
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
			t.Fatalf("a chunk of 4 rows cleared %d rows with more %v, %v; want %d", deleted, more, err, c.deleted)
		}
		if !marked(c.mark) {
			t.Errorf("the marker does not read %s after a chunk", c.mark)
		}
		if n := readCount(t, st, `SELECT COUNT(*) FROM `+data); n != c.left {
			t.Errorf("the table keeps %d rows after a chunk, want %d", n, c.left)
		}
	}
	if more, deleted, err := st.clearTrash(t.Context(), 4); err != nil || !more || deleted != 0 {
		t.Fatalf("the chunk that drops the empty table gave %d rows with more %v, %v", deleted, more, err)
	}
	if trash := trashOf(t, st); !slices.Equal(trash, []string{words}) {
		t.Errorf("the empty table was not dropped alone: %v is left", trash)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = ?`, teardownMarker(data)); n != 0 {
		t.Error("the dropped table kept its marker")
	}
	for _, want := range []int64{2, 1, 0} {
		if more, deleted, err := st.clearTrash(t.Context(), 2); err != nil || !more || deleted != want {
			t.Fatalf("a chunk of the composite key table cleared %d rows with more %v, %v; want %d", deleted, more, err, want)
		}
	}
	if more, _, err := st.clearTrash(t.Context(), 2); err != nil || more {
		t.Fatalf("a clearing with no trash left reports more %v, %v", more, err)
	}
}

// Before the reconcile, an index whose table in the file differs from the declared one is taken out as trash, with its triggers and its
// view, while an index of the declared statement stays as it is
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
		t.Errorf("the changed word index is still there %d times", n)
	}
	names := wordIndex.triggerNames()
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE name IN (?, ?, ?, ?)`, wordIndex.source, names[0], names[1], names[2]); n != 0 {
		t.Errorf("the changed word index left %d of its view and triggers", n)
	}
	if n := virtualTables(t, st, trigramIndex.table); n != 1 {
		t.Errorf("the trigram index of the declared statement reads %d times, want once", n)
	}
	trash := trashOf(t, st)
	if !slices.ContainsFunc(trash, func(name string) bool { return strings.HasSuffix(name, "_messages_fts_data") }) ||
		slices.ContainsFunc(trash, func(name string) bool { return strings.Contains(name, trigramIndex.table) }) {
		t.Errorf("the trash reads %v, want the word index data alone", trash)
	}
}

// A backfill chunk covers the next rows stored messages, never a span of ids: the ids a deleted session left free count for nothing, so a
// chunk past the gap still indexes its full count of messages, and the last chunk takes what is left (upstream
// test_fts_optimize_progress.py, chunks by rows across id gaps)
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
			t.Errorf("a chunk of 4 rows gave done %v at %d of %d covering %d, want done %v at %d of %d covering %d", done, indexed, total, covered,
				want.done, want.indexed, kept[5], want.covered)
		}
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != len(kept) {
		t.Errorf("the word index holds %d messages after the chunks, want %d", n, len(kept))
	}
}
