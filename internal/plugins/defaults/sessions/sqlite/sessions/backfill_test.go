package sessions

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// markBackfill sets high_water and progress markers for the given index prefix.
func markBackfill(t *testing.T, st *store, prefix string, total, indexed int64) {
	t.Helper()
	storeExec(t, st)(`INSERT OR REPLACE INTO state_meta (key, value) VALUES (?, ?), (?, ?)`, prefix+"_high_water", strconv.FormatInt(total, 10),
		prefix+"_progress", strconv.FormatInt(indexed, 10))
}

func indexing(t *testing.T, st *store) *sessionsv1.Indexing {
	t.Helper()
	progress, err := st.Indexing(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return progress
}

// answers returns sorted matching message IDs for each query.
func answers(f *searchFixture, queries ...string) map[string][]int64 {
	f.t.Helper()
	out := map[string][]int64{}
	for _, text := range queries {
		out[text] = sortedIDs(f.ids(searchFor(text)))
	}
	return out
}

func sameAnswers(t *testing.T, label string, got, want map[string][]int64) {
	t.Helper()
	for text, ids := range want {
		if !slices.Equal(got[text], ids) {
			t.Errorf("%s, %s finds %v, want %v", label, text, got[text], ids)
		}
	}
}

// Indexing returns nil when no backfill is running, and otherwise returns the slowest active backfill
// (raw marker values, floored percent capped at 100; high_water of 0 means inactive).
func TestIndexingReportsTheSlowestBackfillAsStored(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if got := indexing(t, st); got != nil {
		t.Fatalf("empty Indexing() = %v", got)
	}
	for _, c := range []struct {
		total, indexed int64
		percent        int32
	}{{10, 4, 40}, {10, 25, 100}, {10, -5, -50}, {3, 1, 33}} {
		markBackfill(t, st, wordBackfill, c.total, c.indexed)
		if got := indexing(t, st); got.GetTotal() != c.total || got.GetIndexed() != c.indexed || got.GetPercent() != c.percent {
			t.Errorf("markers %d/%d = %v, want %d%%", c.indexed, c.total, got, c.percent)
		}
	}
	markBackfill(t, st, wordBackfill, 10, 4)
	markBackfill(t, st, trigramBackfill, 10, 2)
	if got := indexing(t, st); got.GetIndexed() != 2 || got.GetTotal() != 10 || got.GetPercent() != 20 {
		t.Errorf("trigram backfill behind word backfill = %v", got)
	}
	markBackfill(t, st, bigramBackfill, 40, 2)
	if got := indexing(t, st); got.GetIndexed() != 2 || got.GetTotal() != 40 || got.GetPercent() != 5 {
		t.Errorf("slowest bigram backfill = %v", got)
	}
	for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
		markBackfill(t, st, prefix, 0, 0)
	}
	if got := indexing(t, st); got != nil {
		t.Errorf("zero high_water reported %v", got)
	}
}

// Search scans unindexed gap rows during an active backfill so results match both before and after completion.
func TestSearchFindsTheRowsABackfillHasYetToReach(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	before := answers(f, "quick", "needle", "toolbody")
	if err := f.st.reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := indexing(t, f.st); got.GetIndexed() != 0 || got.GetTotal() != rows[len(rows)-1] {
		t.Errorf("initial backfill = %v", got)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != 0 {
		t.Fatalf("reset word index contains %d rows", n)
	}
	sameAnswers(t, "while backfill runs", answers(f, "quick", "needle", "toolbody"), before)
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	if got := indexing(t, f.st); got != nil {
		t.Errorf("finished backfill = %v", got)
	}
	sameAnswers(t, "after backfill completes", answers(f, "quick", "needle", "toolbody"), before)
}

// gap strips ASCII control separators (0x1c-0x1f) adjacent to quotes like Python str.strip (upstream _search_unindexed_gap).
func TestGapStripsTheSeparatorsBesideAQuote(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	if err := f.st.reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, done, err := f.st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, query := range []string{"needle", "\"\x1cneedle\"", "\"needle\x1f\"", "\"\x1d needle\x1e\""} {
		hits, err := f.st.gap(t.Context(), db, query, -1, searchFor(query))
		if err != nil {
			t.Fatalf("gap(%q) failed: %v", query, err)
		}
		var ids []int64
		for _, hit := range hits {
			ids = append(ids, hit.GetId())
		}
		if !slices.Equal(ids, picked(rows, 2)) {
			t.Errorf("gap(%q) = %v, want %v", query, ids, picked(rows, 2))
		}
	}
}

// Foreground backfill progress reports stored message counts rather than raw ID gaps (upstream _BackfillProgress).
func TestFillTellsProgressInStoredMessages(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("kept", "cli", searchStart)
	f.session("gone", "cli", searchStart)
	for i := range 5 {
		f.add("kept", searchRow{role: "user", content: "kept row", at: searchStart + float64(i)})
	}
	for i := range 100 {
		f.add("gone", searchRow{role: "user", content: "gone row", at: searchStart + 10 + float64(i)})
	}
	for i := range 5 {
		f.add("kept", searchRow{role: "user", content: "later row", at: searchStart + 200 + float64(i)})
	}
	storeExec(t, f.st)(`DELETE FROM messages WHERE session_id = 'gone'`)
	if err := f.st.reindex(t.Context()); err != nil {
		t.Fatal(err)
	}
	told := map[string][2]int64{}
	if err := f.st.fill(t.Context(), false, func(label string, indexed, total int64, _ bool) {
		told[label] = [2]int64{indexed, total}
	}); err != nil {
		t.Fatal(err)
	}
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		if got := told[i.table]; got != [2]int64{10, 10} {
			t.Errorf("%s final progress = %d/%d, want 10/10", i.table, got[0], got[1])
		}
	}
}

// filled reports 100% when total is zero and clamps indexed to total (upstream _BackfillProgress.info).
func TestFilledReadsAnEmptyBackfillAsDone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		indexed, total int64
		percent, count string
	}{{0, 0, "100%", "0 of 0"}, {5, 0, "100%", "0 of 0"}, {1, 3, "33%", "1 of 3"}, {7, 3, "100%", "3 of 3"}} {
		line := filled(wordIndex.table, c.indexed, c.total)
		if !strings.Contains(line, ": "+c.percent+" done") || !strings.Contains(line, ", "+c.count+" messages.") {
			t.Errorf("filled(%d, %d) = %q, want %s done and %s messages", c.indexed, c.total, line, c.percent, c.count)
		}
	}
}

// RebuildSearch rebuilds attached indexes without touching active backfill watermarks, leaving unindexed
// gap rows for the backfill to finish without duplicate indexing (upstream test_search_contract.py).
func TestRebuildSearchKeepsEveryAnswerAndLeavesAPendingBackfillPending(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	// Query substrings match both indexed rows and the unindexed backfill gap.
	queries := []string{"quick", "cat", "youer", "needle"}
	before := answers(f, queries...)
	if !slices.Equal(before["cat"], []int64{rows[5]}) {
		t.Fatalf("cat = %v before rebuild", before["cat"])
	}
	rebuilt, err := f.st.RebuildSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if holders := foreignHolders(f.st.path); len(holders) > 0 {
		if rebuilt != 0 {
			t.Errorf("rebuild with foreign holders %v rebuilt %d indexes", holders, rebuilt)
		}
		return
	}
	if rebuilt != 3 {
		t.Errorf("rebuilt = %d, want 3", rebuilt)
	}
	sameAnswers(t, "after rebuild", answers(f, queries...), before)
	markBackfill(t, f.st, wordBackfill, rows[9], rows[3])
	pending := indexing(t, f.st)
	if rebuilt, err := f.st.RebuildSearch(t.Context()); err != nil || rebuilt != 3 {
		t.Fatalf("rebuild during pending backfill = %d, %v", rebuilt, err)
	}
	if got := indexing(t, f.st); got.GetIndexed() != pending.GetIndexed() || got.GetTotal() != pending.GetTotal() {
		t.Errorf("pending backfill after rebuild = %v, want %v", got, pending)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize WHERE id > ? AND id <= ?`, rows[3], rows[9]); n != 0 {
		t.Errorf("rebuild indexed %d pending backfill rows", n)
	}
	sameAnswers(t, "alongside pending backfill", answers(f, queries...), before)
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	storeExec(t, f.st)(`INSERT INTO messages_fts(messages_fts, rank) VALUES ('integrity-check', 1)`)
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != len(rows) {
		t.Errorf("word index rows = %d, want %d", n, len(rows))
	}
	sameAnswers(t, "after backfill completes", answers(f, queries...), before)
}

// RebuildSearch recreates, attaches, and backfills detached indexes.
func TestRebuildSearchRemakesDetachedIndexes(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	rebuilt, err := st.RebuildSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if rebuilt != 0 || !st.stale.Load() {
			t.Errorf("rebuild with foreign holders %v = %d (stale=%v)", holders, rebuilt, st.stale.Load())
		}
		return
	}
	if rebuilt != 3 || st.stale.Load() {
		t.Errorf("detached rebuild = %d (stale=%v)", rebuilt, st.stale.Load())
	}
	if n := indexTriggerCount(t, st); n != len(indexTriggers) {
		t.Errorf("created %d index triggers, want %d", n, len(indexTriggers))
	}
	if got := indexing(t, st); got != nil {
		t.Errorf("rebuilt indexes still filling: %v", got)
	}
	for word, want := range map[string]int{"detached": 1, "damage": 1} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); n != want {
			t.Errorf("rebuilt index matched %d messages for %q, want %d", n, word, want)
		}
	}
}

// RetrySearchRecovery returns false when healthy, during active backoff, when locked, or on halted stores,
// and resets backoff on recovery or halt (upstream test_search_contract.py).
func TestRetrySearchRecoveryTriesOnceWhenTheBackoffAllows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fresh, _ := openTestStore(t, t.TempDir())
	if fresh.RetrySearchRecovery(ctx) || fresh.RetrySearchRecovery(ctx) {
		t.Error("healthy store reported recovery")
	}
	st := staleStore(t)
	st.retrying.retry = retry{after: time.Now().Add(retryLongest), interval: retryLongest}
	if st.RetrySearchRecovery(ctx) || !st.stale.Load() {
		t.Fatal("retry ran during active backoff")
	}
	st.retrying.retry.pids = []int{-1}
	st.retrying.mu.Lock()
	busy := st.RetrySearchRecovery(ctx)
	st.retrying.mu.Unlock()
	if busy || !st.stale.Load() {
		t.Fatal("retry ran while lock was held")
	}
	recovered := st.RetrySearchRecovery(ctx)
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if recovered || !st.stale.Load() {
			t.Errorf("retry with foreign holders %v returned %v", holders, recovered)
		}
	} else {
		if !recovered || st.stale.Load() || st.retrying.retry.interval != 0 {
			t.Errorf("retry after holder change = %v, interval=%s", recovered, st.retrying.retry.interval)
		}
		if n := indexTriggerCount(t, st); n != len(indexTriggers) {
			t.Errorf("retry created %d triggers, want %d", n, len(indexTriggers))
		}
		if st.RetrySearchRecovery(ctx) {
			t.Error("second retry after recovery returned true")
		}
		if hits, err := st.Search(ctx, searchFor("detached")); err != nil || len(hits) != 1 {
			t.Errorf("search after recovery = %v, %v", hits, err)
		}
	}
	halted := staleStore(t)
	halted.retrying.retry = retry{after: time.Now().Add(time.Hour), interval: 5 * time.Minute, pids: []int{-1}}
	halted.mu.Lock()
	halted.halted = errors.New("The file was replaced.")
	halted.mu.Unlock()
	if halted.RetrySearchRecovery(ctx) || !halted.retrying.retry.after.IsZero() || halted.retrying.retry.interval != 0 {
		t.Errorf("retry on halted store retained backoff %v, %s", halted.retrying.retry.after, halted.retrying.retry.interval)
	}
}
