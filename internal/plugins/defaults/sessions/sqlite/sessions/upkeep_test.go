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

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// upkeepQuiet runs a single housekeeping tick and fails if it commits any writes.
func upkeepQuiet(t *testing.T, st *store, what string) {
	t.Helper()
	before := st.writes.Load()
	st.tick(t.Context())
	if n := st.writes.Load() - before; n != 0 {
		t.Fatalf("%s committed %d writes, want 0", what, n)
	}
}

// upkeepRetired returns "1" if epoch is retired or "0" if active.
func upkeepRetired(t *testing.T, st *store, epoch authority.Epoch) string {
	t.Helper()
	return fencedText(t, st, `SELECT retired_at IS NOT NULL FROM runtime_epochs WHERE epoch = ?`, int64(epoch))
}

// tick is a no-op when all epochs are active and no settled results are expired; once a process stops, tick retires its epoch, marks its
// started admissions unknown, releases its sessions, and compacts expired settled results.
func TestHousekeepingTickTakesOverEndedProcessesAndCompactsSettledResults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	first, firstSelf := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	dead, live := begunEpoch(t, first, "first"), begunEpoch(t, second, "second")
	upkeepQuiet(t, second, "tick while all epochs active")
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
	staleEpoch(t, fenceIn(t, first, dead), "late write from ended process after tick")
	if err := fenceIn(t, second, live); err != nil {
		t.Fatalf("tick fenced active epoch: %v", err)
	}
	if status := fencedText(t, second, `SELECT status FROM admissions WHERE admission_id = 'started'`); status != "unknown" {
		t.Fatalf("ended process started admission status = %s, want unknown", status)
	}
	if owner := fencedText(t, second, `SELECT owner FROM sessions WHERE id = ?`, theirs); owner != "" {
		t.Fatalf("ended process session still owned by %q", owner)
	}
	if !settledCompact(t, second, aged) || settledVisited(t, second, fresh) || settledCompact(t, second, fresh) {
		t.Fatalf("aged=%s, fresh=%s", settledStored(t, second, aged), settledStored(t, second, fresh))
	}
	upkeepQuiet(t, second, "tick after takeover and compaction")
}

// Halted stores skip ended-process epoch takeover until writes resume.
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
		t.Fatalf("ended epoch retired = %s before tick, want 0", retired)
	}
	haltWith(second, replaced())
	upkeepQuiet(t, second, "tick on halted store")
	if retired := upkeepRetired(t, second, dead); retired != "0" {
		t.Fatal("tick on halted store retired ended epoch")
	}
	haltWith(second, nil)
	second.tick(t.Context())
	if retired := upkeepRetired(t, second, dead); retired != "1" {
		t.Fatal("tick after unhalt did not retire ended epoch")
	}
	staleEpoch(t, fenceIn(t, first, dead), "late write from ended process after unhalt")
}

// tick retries rebuilding detached search indexes once backoff elapses.
func TestTickRemakesSetAsideSearchIndexes(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	st.tick(t.Context())
	if holders := foreignHolders(st.path); len(holders) > 0 {
		if !st.stale.Load() {
			t.Errorf("tick rebuilt indexes while %v held file", holders)
		}
		return
	}
	if n := indexTriggerCount(t, st); st.stale.Load() || n != len(indexTriggers()) {
		t.Errorf("indexes remained stale=%v with %d/%d triggers", st.stale.Load(), n, len(indexTriggers()))
	}
}

// noteworthy ignores nil, ErrHalted (including wrapped errors), and canceled contexts.
func TestNoteworthyLeavesOutTheEndOfTheServerAndAStoppedStore(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	failed := errors.New("write failed")
	for _, c := range []struct {
		what string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{"write failure", failed, true},
		{"replaced file", replaced(), false},
		{"deleted WAL", lostLog("/data/state.db"), false},
		{"wrapped halt", fmt.Errorf("takeover: %w", replaced()), false},
	} {
		if got := noteworthy(ctx, c.err); got != c.want {
			t.Fatalf("noteworthy(%s) = %v, want %v", c.what, got, c.want)
		}
	}
	cancel()
	if noteworthy(ctx, failed) {
		t.Fatal("noteworthy returned true for canceled context")
	}
}

// Background upkeep and tidy loops exit when ctx is canceled.
func TestHousekeepingLoopsEndWithTheServer(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	authoritySession(t, st)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	st.upkeep(ctx)
	st.tidy(ctx)
}

// Housekeeping collects orphaned spillover files from deleted sessions even when AutoPrune is disabled.
func TestHousekeepingCollectsTheSavedResultsOfRemovedSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if st.config.GetBool(sessionsconfig.AutoPrune) {
		t.Fatal("AutoPrune enabled by default in fresh config")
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
		t.Fatalf("recorded spillover candidates = %v", got)
	}
	if err := st.housekeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := spillRecorded(t, st); len(got) != 0 {
		t.Fatalf("remaining spillover candidates = %v", got)
	}
	if _, err := os.Stat(filepath.Join(folder, "gone.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unreferenced spillover file still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, "kept.txt")); err != nil {
		t.Fatalf("referenced spillover file missing: %v", err)
	}
}

// upkeepStats queries Stats across all profiles.
func upkeepStats(t *testing.T, st *store) *sessionsv1.StatsResponse {
	t.Helper()
	stats, err := st.Stats(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

// upkeepNumber dereferences n or returns -1 if nil.
func upkeepNumber(n *int64) int64 {
	if n == nil {
		return -1
	}
	return *n
}

// upkeepRows inserts a session with count messages into the default profile.
func upkeepRows(t *testing.T, st *store, count int) {
	t.Helper()
	write := storeExec(t, st)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'default', 'cli', 1)`)
	for i := range count {
		write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s', 'user', ?, ?, ?)`, "fact row "+strconv.Itoa(i),
			i+1, "f"+strconv.Itoa(i))
	}
}

// Stats gathers page counts, WAL size, journal mode, search table presence, pending trash teardown, and backfill state.
func TestStatsReadEachFactOfTheDatabaseFile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 20)
	stats := upkeepStats(t, st)
	if stats.GetSessions() != 1 || stats.GetMessages() != 20 {
		t.Fatalf("stats = (%d sessions, %d messages), want (1, 20)", stats.GetSessions(), stats.GetMessages())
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
			t.Errorf("%s = %d, want %d", c.what, upkeepNumber(c.got), c.want)
		}
	}
	var logged int64
	if info, err := os.Stat(st.path + "-wal"); err == nil {
		logged = info.Size()
	}
	if got := upkeepNumber(stats.WalSizeBytes); got != logged {
		t.Errorf("WAL size = %d, want %d", got, logged)
	}
	if mode := fencedText(t, st, "PRAGMA journal_mode"); mode == "" || stats.GetJournalMode() != mode {
		t.Errorf("journal_mode = %q, want %q", stats.GetJournalMode(), mode)
	}
	if !slices.Equal(stats.GetSearchTables(), searchTables) {
		t.Errorf("search tables = %v, want %v", stats.GetSearchTables(), searchTables)
	}
	if r := stats.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("unexpected rebuild stats without active rebuild: %v", r)
	}

	markBackfill(t, st, wordBackfill, 30, 12)
	deferred := `{"attempts": 2, "futile": false, "holder_pids": [7]}`
	storeExec(t, st)(`INSERT OR REPLACE INTO state_meta (key, value) VALUES (?, ?)`, deferralKey, deferred)
	if r := upkeepStats(t, st).GetRebuild(); upkeepNumber(r.Progress) != 12 || upkeepNumber(r.HighWater) != 30 || !r.GetPending() ||
		r.GetDeferral() != deferred {
		t.Errorf("rebuild stats at 12/30 = %v", r)
	}
	markBackfill(t, st, wordBackfill, 30, 30)
	if r := upkeepStats(t, st).GetRebuild(); r.GetPending() {
		t.Error("completed backfill reported as pending")
	}
	markBackfill(t, st, bigramBackfill, 40, 3)
	if r := upkeepStats(t, st).GetRebuild(); !r.GetPending() || upkeepNumber(r.Progress) != 30 {
		t.Errorf("incomplete bigram backfill rebuild stats = %v, want pending=true with word progress=30", r)
	}
	storeExec(t, st)(`DELETE FROM state_meta WHERE key = ?`, wordBackfill+"_progress")
	markBackfill(t, st, bigramBackfill, 40, 40)
	if r := upkeepStats(t, st).GetRebuild(); !r.GetPending() || r.Progress != nil || upkeepNumber(r.HighWater) != 30 {
		t.Errorf("missing progress marker rebuild stats = %v, want pending=true with nil progress", r)
	}
	if stats := upkeepStats(t, st); stats.GetSearchTablesUnknown() {
		t.Error("SearchTablesUnknown true on readable store")
	}

	// Dropped search indexes report empty SearchTables with SearchTablesUnknown=false.
	dropped, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, dropped, 1)
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		for _, trigger := range i.triggerNames() {
			storeExec(t, dropped)("DROP TRIGGER IF EXISTS " + trigger)
		}
		storeExec(t, dropped)("DROP TABLE " + i.table)
	}
	if stats := upkeepStats(t, dropped); len(stats.GetSearchTables()) != 0 || stats.GetSearchTablesUnknown() {
		t.Errorf("dropped search indexes = %v (unknown=%v), want empty with unknown=false", stats.GetSearchTables(),
			stats.GetSearchTablesUnknown())
	}
	if upkeepStats(t, st).GetSearchTeardownPending() {
		t.Error("SearchTeardownPending true with no trash tables")
	}
	storeExec(t, st)(`CREATE TABLE fts_trash_test_messages_fts_data (id INTEGER PRIMARY KEY, block BLOB)`)
	if !upkeepStats(t, st).GetSearchTeardownPending() {
		t.Error("SearchTeardownPending false with trash table present")
	}
}

// Unreadable or malformed individual metrics remain unset without failing healthy metrics or WAL size checks.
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
		t.Errorf("non-numeric high_water = %d, progress = %d; want nil and 12", upkeepNumber(r.HighWater),
			upkeepNumber(r.Progress))
	}
	if r.GetPending() {
		t.Error("Pending true for non-numeric high_water")
	}
	if r.GetDeferral() != "" {
		t.Errorf("non-object deferral = %q, want empty", r.GetDeferral())
	}
	if stats.PageCount == nil || stats.PageSize == nil || stats.FreelistCount == nil || stats.LogicalSizeBytes == nil || stats.WalSizeBytes == nil ||
		stats.GetJournalMode() == "" || len(stats.GetSearchTables()) != len(searchTables) {
		t.Errorf("healthy stats affected: %v", stats)
	}
	write(`UPDATE state_meta SET value = 'some' WHERE key = ?`, wordBackfill+"_progress")
	if r := upkeepStats(t, st).GetRebuild(); r.Progress != nil {
		t.Errorf("non-numeric progress = %d, want nil", upkeepNumber(r.Progress))
	}

	bare := filepath.Join(t.TempDir(), "bare.db")
	execer(t, openDB(t, "file:"+bare))(`CREATE TABLE kept (id INTEGER PRIMARY KEY)`)
	out := &sessionsv1.StatsResponse{}
	fileFacts(t.Context(), bare, out)
	if out.PageCount == nil || out.PageSize == nil || out.FreelistCount == nil || out.LogicalSizeBytes == nil || out.GetJournalMode() != "delete" {
		t.Errorf("bare db page/journal stats = %v", out)
	}
	if got := upkeepNumber(out.WalSizeBytes); got != 0 {
		t.Errorf("bare db WAL size = %d, want 0", got)
	}
	if len(out.GetSearchTables()) != 0 || out.GetSearchTablesUnknown() {
		t.Errorf("bare db search tables = %v (unknown=%v), want empty known", out.GetSearchTables(), out.GetSearchTablesUnknown())
	}
	if r := out.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("bare db rebuild stats = %v", r)
	}

	missing := &sessionsv1.StatsResponse{}
	fileFacts(t.Context(), filepath.Join(t.TempDir(), "missing.db"), missing)
	if missing.PageCount != nil || missing.PageSize != nil || missing.FreelistCount != nil || missing.LogicalSizeBytes != nil ||
		missing.GetJournalMode() != "" || len(missing.GetSearchTables()) != 0 || !missing.GetSearchTablesUnknown() {
		t.Errorf("missing db stats = %v, want connection stats nil and SearchTablesUnknown=true", missing)
	}
	if got := upkeepNumber(missing.WalSizeBytes); got != 0 {
		t.Errorf("missing db WAL size = %d, want 0", got)
	}
	if r := missing.GetRebuild(); r.Progress != nil || r.HighWater != nil || r.GetPending() || r.GetDeferral() != "" {
		t.Errorf("missing db rebuild stats = %v", r)
	}
	if missing.GetSearchTeardownPending() {
		t.Error("SearchTeardownPending true on missing db")
	}
}
