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

// markBackfill stores the markers of a backfill of the index with the prefix: the highest id it indexes and how far it got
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

// answers returns the sorted ids that each query finds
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

// Indexing reports nothing while no backfill runs, and otherwise the backfill furthest from done: its marker as stored, not held within its
// range, its highest id, and the percent done, truncated and 100 at most. A highest id of zero means none runs
func TestIndexingReportsTheSlowestBackfillAsStored(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if got := indexing(t, st); got != nil {
		t.Fatalf("a store without a backfill reports %v", got)
	}
	for _, c := range []struct {
		total, indexed int64
		percent        int32
	}{{10, 4, 40}, {10, 25, 100}, {10, -5, -50}, {3, 1, 33}} {
		markBackfill(t, st, wordBackfill, c.total, c.indexed)
		if got := indexing(t, st); got.GetTotal() != c.total || got.GetIndexed() != c.indexed || got.GetPercent() != c.percent {
			t.Errorf("the markers %d of %d report %v, want %d%%", c.indexed, c.total, got, c.percent)
		}
	}
	markBackfill(t, st, wordBackfill, 10, 4)
	markBackfill(t, st, trigramBackfill, 10, 2)
	if got := indexing(t, st); got.GetIndexed() != 2 || got.GetTotal() != 10 || got.GetPercent() != 20 {
		t.Errorf("the trigram backfill behind the word backfill reports %v", got)
	}
	markBackfill(t, st, bigramBackfill, 40, 2)
	if got := indexing(t, st); got.GetIndexed() != 2 || got.GetTotal() != 40 || got.GetPercent() != 5 {
		t.Errorf("the bigram backfill furthest behind reports %v", got)
	}
	for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
		markBackfill(t, st, prefix, 0, 0)
	}
	if got := indexing(t, st); got != nil {
		t.Errorf("highest ids of zero report %v", got)
	}
}

// A search while a backfill fills emptied indexes scans the messages the backfill has yet to reach, so it finds what it found before, and
// once the backfill is done the indexes answer the same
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
		t.Errorf("the backfill over every row reports %v", got)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != 0 {
		t.Fatalf("the word index made again holds %d rows", n)
	}
	sameAnswers(t, "while the backfill runs", answers(f, "quick", "needle", "toolbody"), before)
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	if got := indexing(t, f.st); got != nil {
		t.Errorf("a finished backfill reports %v", got)
	}
	sameAnswers(t, "once the backfill is done", answers(f, "quick", "needle", "toolbody"), before)
}

// The scan of the messages a backfill has yet to reach strips each word of the query the way upstream's str.strip does, so a quoted phrase
// with one of the ASCII separators 0x1c to 0x1f beside a quote scans for the word inside it (upstream _search_unindexed_gap)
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
			t.Fatalf("the scan for %q failed: %v", query, err)
		}
		var ids []int64
		for _, hit := range hits {
			ids = append(ids, hit.GetId())
		}
		if !slices.Equal(ids, picked(rows, 2)) {
			t.Errorf("the scan for %q finds %v, want %v", query, ids, picked(rows, 2))
		}
	}
}

// The progress a foreground fill tells counts stored messages, not ids, so the ids a deleted session left free count for nothing and the
// last report of each index reads every message done (upstream _BackfillProgress)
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
			t.Errorf("the fill of %s last told %d of %d messages, want 10 of 10", i.table, got[0], got[1])
		}
	}
}

// A progress line counts a backfill with no messages left as done, as upstream's _BackfillProgress.info does, holds the percent at 100 and
// never counts more messages indexed than there are
func TestFilledReadsAnEmptyBackfillAsDone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		indexed, total int64
		percent, count string
	}{{0, 0, "100%", "0 of 0"}, {5, 0, "100%", "0 of 0"}, {1, 3, "33%", "1 of 3"}, {7, 3, "100%", "3 of 3"}} {
		line := filled(wordIndex.table, c.indexed, c.total)
		if !strings.Contains(line, ": "+c.percent+" done") || !strings.Contains(line, ", "+c.count+" messages.") {
			t.Errorf("filled(%d, %d) reads %q, want %s done and %s messages", c.indexed, c.total, line, c.percent, c.count)
		}
	}
}

// RebuildSearch rebuilds each attached index in a commit of its own and returns how many it rebuilt, and every search answers as before. A
// backfill under way stays pending as it was: the rebuild leaves the messages it has yet to reach to it, which it then indexes once, so
// the index passes its integrity check (upstream test_search_contract.py, rebuild keeps every answer and leaves a pending rebuild pending)
func TestRebuildSearchKeepsEveryAnswerAndLeavesAPendingBackfillPending(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	// A pending backfill answers the messages it has yet to reach by parts of words, so each query here finds the same rows either way
	queries := []string{"quick", "cat", "youer", "needle"}
	before := answers(f, queries...)
	if !slices.Equal(before["cat"], []int64{rows[5]}) {
		t.Fatalf("cat finds %v before the rebuild", before["cat"])
	}
	rebuilt, err := f.st.RebuildSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if holders := foreignHolders(f.st.path); len(holders) > 0 {
		if rebuilt != 0 {
			t.Errorf("a rebuild while %v hold the file rebuilt %d indexes", holders, rebuilt)
		}
		return
	}
	if rebuilt != 3 {
		t.Errorf("the rebuild rebuilt %d indexes, want 3", rebuilt)
	}
	sameAnswers(t, "after the rebuild", answers(f, queries...), before)
	markBackfill(t, f.st, wordBackfill, rows[9], rows[3])
	pending := indexing(t, f.st)
	if rebuilt, err := f.st.RebuildSearch(t.Context()); err != nil || rebuilt != 3 {
		t.Fatalf("the rebuild beside a pending backfill gave %d, %v", rebuilt, err)
	}
	if got := indexing(t, f.st); got.GetIndexed() != pending.GetIndexed() || got.GetTotal() != pending.GetTotal() {
		t.Errorf("the pending backfill reads %v after the rebuild, want %v", got, pending)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize WHERE id > ? AND id <= ?`, rows[3], rows[9]); n != 0 {
		t.Errorf("the rebuild indexed %d messages the backfill has yet to reach", n)
	}
	sameAnswers(t, "beside the pending backfill", answers(f, queries...), before)
	if err := f.st.fill(t.Context(), false, nil); err != nil {
		t.Fatal(err)
	}
	storeExec(t, f.st)(`INSERT INTO messages_fts(messages_fts, rank) VALUES ('integrity-check', 1)`)
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != len(rows) {
		t.Errorf("the word index holds %d messages, want %d", n, len(rows))
	}
	sameAnswers(t, "once the backfill is done", answers(f, queries...), before)
}

// RebuildSearch on a store whose indexes are set aside after damage makes them again whole, attached and filled, so they serve searches
// again once it returns
func TestRebuildSearchRemakesDetachedIndexes(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	rebuilt, err := st.RebuildSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if rebuilt != 0 || !st.stale.Load() {
			t.Errorf("a rebuild while %v hold the file gave %d with the indexes set aside %v", holders, rebuilt, st.stale.Load())
		}
		return
	}
	if rebuilt != 3 || st.stale.Load() {
		t.Errorf("the rebuild of detached indexes gave %d with the indexes set aside %v", rebuilt, st.stale.Load())
	}
	if n := indexTriggerCount(t, st); n != len(indexTriggers) {
		t.Errorf("the rebuild made %d index triggers, want %d", n, len(indexTriggers))
	}
	if got := indexing(t, st); got != nil {
		t.Errorf("the rebuilt indexes still fill: %v", got)
	}
	for word, want := range map[string]int{"detached": 1, "damage": 1} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?`, word); n != want {
			t.Errorf("the rebuilt index finds %d messages for %q, want %d", n, word, want)
		}
	}
}

// RetrySearchRecovery is false while nothing was put off, inside the backoff while the same processes hold the file, while another try
// holds the shared backoff, and on a halted store, whose backoff starts over. A try after the holders changed rebuilds the indexes and starts
// the backoff over (upstream test_search_contract.py, retry false with nothing deferred)
func TestRetrySearchRecoveryTriesOnceWhenTheBackoffAllows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fresh, _ := openTestStore(t, t.TempDir())
	if fresh.RetrySearchRecovery(ctx) || fresh.RetrySearchRecovery(ctx) {
		t.Error("a store with nothing put off reports a recovery")
	}
	st := staleStore(t)
	st.retrying.retry = retry{after: time.Now().Add(retryLongest), interval: retryLongest}
	if st.RetrySearchRecovery(ctx) || !st.stale.Load() {
		t.Fatal("a retry inside the backoff rebuilt the indexes")
	}
	st.retrying.retry.pids = []int{-1}
	st.retrying.mu.Lock()
	busy := st.RetrySearchRecovery(ctx)
	st.retrying.mu.Unlock()
	if busy || !st.stale.Load() {
		t.Fatal("a retry while another holds the backoff rebuilt the indexes")
	}
	recovered := st.RetrySearchRecovery(ctx)
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if recovered || !st.stale.Load() {
			t.Errorf("a retry while %v hold the file reports %v", holders, recovered)
		}
	} else {
		if !recovered || st.stale.Load() || st.retrying.retry.interval != 0 {
			t.Errorf("a retry after the holders changed reports %v with the wait at %s", recovered, st.retrying.retry.interval)
		}
		if n := indexTriggerCount(t, st); n != len(indexTriggers) {
			t.Errorf("the retry made %d index triggers, want %d", n, len(indexTriggers))
		}
		if st.RetrySearchRecovery(ctx) {
			t.Error("a retry after the recovery reports another")
		}
		if hits, err := st.Search(ctx, searchFor("detached")); err != nil || len(hits) != 1 {
			t.Errorf("the search after the recovery finds %v, %v", hits, err)
		}
	}
	halted := staleStore(t)
	halted.retrying.retry = retry{after: time.Now().Add(time.Hour), interval: 5 * time.Minute, pids: []int{-1}}
	halted.mu.Lock()
	halted.halted = errors.New("The file was replaced.")
	halted.mu.Unlock()
	if halted.RetrySearchRecovery(ctx) || !halted.retrying.retry.after.IsZero() || halted.retrying.retry.interval != 0 {
		t.Errorf("a retry on a halted store kept the backoff %v, %s", halted.retrying.retry.after, halted.retrying.retry.interval)
	}
}
