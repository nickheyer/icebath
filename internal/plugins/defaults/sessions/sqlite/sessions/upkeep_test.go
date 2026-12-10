package sessions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// upkeepQuiet runs one housekeeping tick of the store and fails the test unless the tick committed no write
func upkeepQuiet(t *testing.T, st *store, what string) {
	t.Helper()
	before := st.writes.Load()
	st.tick(t.Context())
	if n := st.writes.Load() - before; n != 0 {
		t.Fatalf("%s committed %d writes, want none", what, n)
	}
}

// upkeepRetired returns whether the epoch is retired, "1", or live, "0"
func upkeepRetired(t *testing.T, st *store, epoch authority.Epoch) string {
	t.Helper()
	return fencedText(t, st, `SELECT retired_at IS NOT NULL FROM runtime_epochs WHERE epoch = ?`, int64(epoch))
}

// A housekeeping tick writes nothing while every epoch holder runs and no settled result is past the retry horizon. Once a process ended,
// one tick takes over its epoch with what it held (its late write is stale_epoch, the input its turn had started is unknown and its session
// is released) and compacts the result that settled past the horizon, while the epoch of the process that ticks and the result settled
// inside the horizon stay as they were. The next tick finds nothing left
func TestHousekeepingTickTakesOverEndedProcessesAndCompactsSettledResults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	dead, live := begunEpoch(t, first, "first"), begunEpoch(t, second, "second")
	upkeepQuiet(t, second, "a tick while every epoch holder runs")
	theirs := authoritySession(t, first)
	if err := first.Own(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	ledgerInsert(t, first, "started", theirs, "[]", "started", "", int64(dead), 1)
	mine := authoritySession(t, second)
	l := ledger{second}
	aged := settledInput(t, second, l, live, mine, "aged", now()-authority.RetryHorizon.Seconds()-3600)
	fresh := settledInput(t, second, l, live, mine, "fresh", now())
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}

	second.tick(ctx)
	staleEpoch(t, fenceIn(t, first, dead), "the late write of the process that ended, after a tick")
	if err := fenceIn(t, second, live); err != nil {
		t.Fatalf("the tick fenced out the process that ran it: %v", err)
	}
	if status := fencedText(t, second, `SELECT status FROM admissions WHERE admission_id = 'started'`); status != "unknown" {
		t.Fatalf("the started input of the process that ended is %s after a tick, want unknown", status)
	}
	if owner := fencedText(t, second, `SELECT owner FROM sessions WHERE id = ?`, theirs); owner != "" {
		t.Fatalf("the session of the process that ended is owned by %q after a tick", owner)
	}
	if !settledCompact(t, second, aged) || settledVisited(t, second, fresh) || settledCompact(t, second, fresh) {
		t.Fatalf("after a tick the result past the horizon reads %s and the one inside it %s", settledStored(t, second, aged),
			settledStored(t, second, fresh))
	}
	upkeepQuiet(t, second, "a tick after the takeover and the compaction")
}

// A tick on a store that stopped saving takes nothing over, since the takeover is a write, and leaves the epoch of the process that ended
// live for the first tick after the store saves again, which takes it over
func TestHousekeepingTickLeavesTheTakeoverOfAStoppedStoreForLater(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	dead := begunEpoch(t, first, "first")
	if err := firstSelf.Close(); err != nil {
		t.Fatal(err)
	}
	if retired := upkeepRetired(t, second, dead); retired != "0" {
		t.Fatalf("the epoch of the process that ended reads retired %s before any tick", retired)
	}
	haltWith(second, replaced())
	upkeepQuiet(t, second, "a tick on a store that stopped saving")
	if retired := upkeepRetired(t, second, dead); retired != "0" {
		t.Fatal("a tick on a store that stopped saving retired the epoch of the process that ended")
	}
	haltWith(second, nil)
	second.tick(t.Context())
	if retired := upkeepRetired(t, second, dead); retired != "1" {
		t.Fatal("the first tick after the store saved again left the epoch of the process that ended live")
	}
	staleEpoch(t, fenceIn(t, first, dead), "the late write of the process that ended, after the store saved again")
}

// The housekeeping tick of a running server makes again the search indexes that a process set aside after damage once the backoff allows,
// as upstream's gateway housekeeping retries the deferred rebuild on every live store (upstream gateway/run.py _housekeeping_deferred_fts_retry)
func TestTickRemakesSetAsideSearchIndexes(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	st.tick(t.Context())
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if !st.stale.Load() {
			t.Errorf("a tick while %v hold the file made the indexes again", holders)
		}
		return
	}
	if n := indexTriggerCount(t, st); st.stale.Load() || n != len(indexTriggers) {
		t.Errorf("the tick left the indexes set aside %v with %d of %d triggers", st.stale.Load(), n, len(indexTriggers))
	}
}

// A failed background step goes to the log, except one cut short by the end of the server and one refused because the store stopped
// saving, wrapped or not
func TestNoteworthyLeavesOutTheEndOfTheServerAndAStoppedStore(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	failed := errors.New("the write failed")
	for _, c := range []struct {
		what string
		err  error
		want bool
	}{
		{"no failure", nil, false},
		{"a failed write", failed, true},
		{"a replaced file", replaced(), false},
		{"a lost write-ahead log", lostLog("/data/state.db"), false},
		{"a wrapped halt", fmt.Errorf("the takeover: %w", replaced()), false},
	} {
		if got := noteworthy(ctx, c.err); got != c.want {
			t.Fatalf("noteworthy(%s) = %v, want %v", c.what, got, c.want)
		}
	}
	cancel()
	if noteworthy(ctx, failed) {
		t.Fatal("a step cut short by the end of the server goes to the log")
	}
}

// The housekeeping tick and the cleanup end with the server: each returns once its context has ended
func TestHousekeepingLoopsEndWithTheServer(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	authoritySession(t, st)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	st.upkeep(ctx)
	st.tidy(ctx)
}

// Every cleanup collects the saved tool results that removed sessions pointed at, also one with Automatic cleanup off that deletes no
// session: a result that no message names goes with its candidate, and a candidate whose name a message still names is forgotten with its
// file kept (upstream session_retention.after_sessions_removed, which run_auto_prune_and_vacuum calls whatever the prune removed)
func TestHousekeepingCollectsTheSavedResultsOfRemovedSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if st.config.GetBool(sessionsconfig.AutoPrune) {
		t.Fatal("Automatic cleanup is on in a new settings folder")
	}
	gone, keep := authoritySession(t, st), authoritySession(t, st)
	spillAppend(t, st, gone, plainMessage(sessionsv1.Role_ROLE_USER, "Saved to spillover/gone.txt and spillover/kept.txt"))
	spillAppend(t, st, keep, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/kept.txt"))
	folder := filepath.Join(st.config.ProfileDir("default"), filepath.FromSlash(tools.SpillDir))
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gone.txt", "kept.txt"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Delete(t.Context(), gone); err != nil {
		t.Fatal(err)
	}
	if got := spillRecorded(t, st); !slices.Equal(got, []string{"gone.txt", "kept.txt"}) {
		t.Fatalf("the delete recorded %v", got)
	}
	if err := st.housekeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := spillRecorded(t, st); len(got) != 0 {
		t.Fatalf("the cleanup left the candidates %v", got)
	}
	if _, err := os.Stat(filepath.Join(folder, "gone.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the result no message names is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, "kept.txt")); err != nil {
		t.Fatalf("the result a message still names went: %v", err)
	}
}

// upkeepStats returns the statistics of the store for every profile
func upkeepStats(t *testing.T, st *store) *sessionsv1.StatsResponse {
	t.Helper()
	stats, err := st.Stats(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

// upkeepNumber returns the number a statistic holds, and -1 for a statistic left unset
func upkeepNumber(n *int64) int64 {
	if n == nil {
		return -1
	}
	return *n
}

// upkeepRows stores a session of the default profile with count messages
func upkeepRows(t *testing.T, st *store, count int) {
	t.Helper()
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i := range count {
		write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', ?, ?, ?)`, "fact row "+strconv.Itoa(i),
			i+1, "f"+strconv.Itoa(i))
	}
}

// Stats reads each statistic of the database file that upstream collect_state_db_stats reports, each on a connection of its own that can't
// write: the page count, page size and free pages as the file reports them, the logical size they make, the size of the write-ahead log,
// the journal mode, the search index tables the catalog lists, and the rebuild state in state_meta. The id the word backfill got to and its
// highest id come back as stored, the rebuild is pending while a backfill of any index has a highest id it has yet to reach, a missing
// progress marker counting as none made, and the deferral record comes back as stored. A store whose search indexes are gone lists none
// and knows it
func TestStatsReadEachFactOfTheDatabaseFile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 20)
	stats := upkeepStats(t, st)
	if stats.GetSessions() != 1 || stats.GetMessages() != 20 {
		t.Fatalf("the statistics count %d sessions and %d messages, want 1 and 20", stats.GetSessions(), stats.GetMessages())
	}
	pages, size := int64(readCount(t, st, "PRAGMA page_count")), int64(readCount(t, st, "PRAGMA page_size"))
	free := int64(readCount(t, st, "PRAGMA freelist_count"))
	for _, c := range []struct {
		what string
		got  *int64
		want int64
	}{
		{"page count", stats.PageCount, pages},
		{"page size", stats.PageSize, size},
		{"free page count", stats.FreelistCount, free},
		{"logical size", stats.LogicalSizeBytes, pages * size},
	} {
		if c.got == nil || *c.got != c.want {
			t.Errorf("the %s reads %d, want %d", c.what, upkeepNumber(c.got), c.want)
		}
	}
	var logged int64
	if info, err := os.Stat(st.path + "-wal"); err == nil {
		logged = info.Size()
	}
	if got := upkeepNumber(stats.WalSizeBytes); got != logged {
		t.Errorf("the write-ahead log reads %d bytes, want %d", got, logged)
	}
	if mode := fencedText(t, st, "PRAGMA journal_mode"); mode == "" || stats.GetJournalMode() != mode {
		t.Errorf("the journal mode reads %q, want %q from the file", stats.GetJournalMode(), mode)
	}
	if !slices.Equal(stats.GetSearchTables(), searchTables) {
		t.Errorf("the search tables read %v, want %v", stats.GetSearchTables(), searchTables)
	}
	if r := stats.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("a store without a rebuild reads the rebuild %v", r)
	}

	markBackfill(t, st, wordBackfill, 30, 12)
	deferred := `{"attempts": 2, "futile": false, "holder_pids": [7]}`
	storeExec(t, st)(`INSERT OR REPLACE INTO state_meta (key, value) VALUES (?, ?)`, deferralKey, deferred)
	if r := upkeepStats(t, st).GetRebuild(); upkeepNumber(r.Progress) != 12 || upkeepNumber(r.HighWater) != 30 || !r.GetPending() ||
		r.GetDeferral() != deferred {
		t.Errorf("a backfill at 12 of 30 with a deferral record reads the rebuild %v", r)
	}
	markBackfill(t, st, wordBackfill, 30, 30)
	if r := upkeepStats(t, st).GetRebuild(); r.GetPending() {
		t.Error("a backfill at its highest id reads as pending")
	}
	markBackfill(t, st, bigramBackfill, 40, 3)
	if r := upkeepStats(t, st).GetRebuild(); !r.GetPending() || upkeepNumber(r.Progress) != 30 {
		t.Errorf("a bigram backfill short of its end reads the rebuild %v, want it pending beside the word backfill markers", r)
	}
	storeExec(t, st)(`DELETE FROM state_meta WHERE key = ?`, wordBackfill+"_progress")
	markBackfill(t, st, bigramBackfill, 40, 40)
	if r := upkeepStats(t, st).GetRebuild(); !r.GetPending() || r.Progress != nil || upkeepNumber(r.HighWater) != 30 {
		t.Errorf("a highest id without a progress marker reads the rebuild %v, want it pending from no progress", r)
	}
	if stats := upkeepStats(t, st); stats.GetSearchTablesUnknown() {
		t.Error("a read of the search tables that succeeded reads as unknown")
	}

	// A store whose search indexes are gone lists no search table, and knows it
	dropped, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, dropped, 1)
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		for _, trigger := range i.triggerNames() {
			storeExec(t, dropped)("DROP TRIGGER IF EXISTS " + trigger)
		}
		storeExec(t, dropped)("DROP TABLE " + i.table)
	}
	if stats := upkeepStats(t, dropped); len(stats.GetSearchTables()) != 0 || stats.GetSearchTablesUnknown() {
		t.Errorf("a store without search indexes lists %v with unknown %v, want none known", stats.GetSearchTables(),
			stats.GetSearchTablesUnknown())
	}
	if upkeepStats(t, st).GetSearchTeardownPending() {
		t.Error("a store with no trash table reads a teardown as pending")
	}
	storeExec(t, st)(`CREATE TABLE fts_trash_test_messages_fts_data (id INTEGER PRIMARY KEY, block BLOB)`)
	if !upkeepStats(t, st).GetSearchTeardownPending() {
		t.Error("a trash table waiting to be cleared reads as no teardown pending")
	}
}

// A statistic whose read fails stays unset and every other one comes back: a highest id or a progress marker that is no whole number, a
// deferral record that is no JSON object, every state_meta read of a file without the store's tables, and every read through a connection
// of a file that is not there, whose log still reads as no bytes, since its size needs no connection
func TestStatsLeaveAFactWhoseReadFailsUnset(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 5)
	markBackfill(t, st, wordBackfill, 30, 12)
	write := storeExec(t, st)
	write(`UPDATE state_meta SET value = 'many' WHERE key = ?`, wordBackfill+"_high_water")
	write(`INSERT OR REPLACE INTO state_meta (key, value) VALUES (?, ?)`, deferralKey, `[1, 2]`)
	stats := upkeepStats(t, st)
	r := stats.GetRebuild()
	if r.HighWater != nil || upkeepNumber(r.Progress) != 12 {
		t.Errorf("a highest id that is no number reads %d with the progress %d, want it unset beside 12", upkeepNumber(r.HighWater),
			upkeepNumber(r.Progress))
	}
	if r.GetPending() {
		t.Error("a backfill whose highest id is no number reads as pending")
	}
	if r.GetDeferral() != "" {
		t.Errorf("a deferral record that is no JSON object reads %q", r.GetDeferral())
	}
	if stats.PageCount == nil || stats.PageSize == nil || stats.FreelistCount == nil || stats.LogicalSizeBytes == nil || stats.WalSizeBytes == nil ||
		stats.GetJournalMode() == "" || len(stats.GetSearchTables()) != len(searchTables) {
		t.Errorf("the statistics whose read succeeded came back as %v", stats)
	}
	write(`UPDATE state_meta SET value = 'some' WHERE key = ?`, wordBackfill+"_progress")
	if r := upkeepStats(t, st).GetRebuild(); r.Progress != nil {
		t.Errorf("a progress marker that is no number reads %d", upkeepNumber(r.Progress))
	}

	bare := filepath.Join(t.TempDir(), "bare.db")
	execer(t, openDB(t, "file:"+bare))(`CREATE TABLE kept (id INTEGER PRIMARY KEY)`)
	out := &sessionsv1.StatsResponse{}
	fileFacts(t.Context(), bare, out)
	if out.PageCount == nil || out.PageSize == nil || out.FreelistCount == nil || out.LogicalSizeBytes == nil || out.GetJournalMode() != "delete" {
		t.Errorf("a file without the store's tables reads the page facts and journal mode %v", out)
	}
	if got := upkeepNumber(out.WalSizeBytes); got != 0 {
		t.Errorf("a file without a write-ahead log reads a log of %d bytes", got)
	}
	if len(out.GetSearchTables()) != 0 || out.GetSearchTablesUnknown() {
		t.Errorf("a file without search indexes lists %v with unknown %v, want none known", out.GetSearchTables(), out.GetSearchTablesUnknown())
	}
	if r := out.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("a file without state_meta reads the rebuild %v", r)
	}

	missing := &sessionsv1.StatsResponse{}
	fileFacts(t.Context(), filepath.Join(t.TempDir(), "missing.db"), missing)
	if missing.PageCount != nil || missing.PageSize != nil || missing.FreelistCount != nil || missing.LogicalSizeBytes != nil ||
		missing.GetJournalMode() != "" || len(missing.GetSearchTables()) != 0 || !missing.GetSearchTablesUnknown() {
		t.Errorf("a file that is not there reads %v, want every fact a connection reads unset and the search tables unknown", missing)
	}
	if got := upkeepNumber(missing.WalSizeBytes); got != 0 {
		t.Errorf("a file that is not there reads a log of %d bytes", got)
	}
	if r := missing.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("a file that is not there reads the rebuild %v", r)
	}
	if missing.GetSearchTeardownPending() {
		t.Error("a file that is not there reads a teardown as pending")
	}
}
