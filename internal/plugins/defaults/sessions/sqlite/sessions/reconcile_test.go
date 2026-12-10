package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// reconcileLag drops a declared table, index, and column from path to simulate schema lag.
func reconcileLag(t *testing.T, path string) {
	t.Helper()
	rawRun(t, path, `DROP TABLE telegram_topic_modes`, `DROP INDEX idx_obligations_state`,
		`ALTER TABLE delivery_obligations DROP COLUMN last_error`)
}

// reconcileCurrent asserts that the table, column, and index dropped by reconcileLag are present and drift is empty.
func reconcileCurrent(t *testing.T, path string) {
	t.Helper()
	if reason, _, err := fileDrift(t.Context(), path); err != nil || reason != "" {
		t.Fatalf("unexpected remaining drift %q, %v", reason, err)
	}
	for _, name := range []string{"telegram_topic_modes", "idx_obligations_state"} {
		if rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name) != 1 {
			t.Errorf("%s is missing", name)
		}
	}
	if rawCount(t, path, `SELECT COUNT(*) FROM pragma_table_info('delivery_obligations') WHERE name = 'last_error'`) != 1 {
		t.Error("delivery_obligations.last_error is missing")
	}
}

// reconcileCopy copies path to a sibling file named name via SQLite backup.
func reconcileCopy(t *testing.T, path, name string) string {
	t.Helper()
	copied := filepath.Join(filepath.Dir(path), name)
	if err := sqlitex.Copy(t.Context(), path, copied, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	return copied
}

// reconcileHeld opens an exclusive SQLite write transaction on path until test cleanup.
func reconcileHeld(t *testing.T, path string) func() {
	t.Helper()
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		conn.Close()
		db.Close()
		t.Fatal(err)
	}
	let := func() {
		conn.ExecContext(context.Background(), "ROLLBACK")
		conn.Close()
		db.Close()
	}
	t.Cleanup(let)
	return let
}

// reconcileRecord reads the lock holder record from path's first-open lock file starting at byte offset 1.
func reconcileRecord(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path + firstOpenLock)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 256)
	n, _ := f.ReadAt(buf, 1)
	return strings.TrimSpace(string(buf[:n]))
}

// Verify SchemaDrift reports missing tables and columns read-only without modifying or creating files.
func TestSchemaDriftNamesWhatTheFileLacksWithoutChangingIt(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	a := admin{st}
	if reason, err := a.SchemaDrift(t.Context()); err != nil || reason != "" {
		t.Fatalf("current database drift = %q, %v, want empty", reason, err)
	}
	reconcileLag(t, path)
	sum := fileSum(t, path)
	reason, err := a.SchemaDrift(t.Context())
	if err != nil || !strings.Contains(reason, "the table telegram_topic_modes is missing") ||
		!strings.Contains(reason, "the column delivery_obligations.last_error is missing") {
		t.Fatalf("lagging database drift = %q, %v", reason, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("SchemaDrift modified the file")
	}
	if again, err := (admin{&store{config: st.config}}).SchemaDrift(t.Context()); err != nil || again != reason {
		t.Fatalf("fresh store SchemaDrift = %q, %v, want %q", again, err, reason)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, _, err := fileDrift(t.Context(), missing); !errors.Is(err, fault.ErrPersistence) || fsx.Lexists(missing) {
		t.Fatalf("missing file returned %v or created file", err)
	}
}

// Verify RepairDeclared reconciles missing schema objects via scratch promotion while preserving inode identity,
// history, journal mode, and removing temporary copies and corruption latches.
func TestRepairDeclaredCatchesUpALaggingFile(t *testing.T) {
	t.Parallel()
	for _, backup := range []bool{true, false} {
		t.Run(strconv.FormatBool(backup), func(t *testing.T) {
			st, path, _ := repairFixture(t)
			reconcileLag(t, path)
			before := identityOf(t, path)
			mode, _ := journalOf(t.Context(), path)
			latch(path, "latched for test")
			repaired, err := (admin{st}).RepairDeclared(t.Context(), backup)
			if err != nil || !repaired.Repaired || repaired.Strategy != reconcileStrategy || repaired.Failure != "" {
				t.Fatalf("RepairDeclared = %+v, %v", repaired, err)
			}
			kept := 0
			if backup {
				kept = 1
			}
			if (repaired.Backup != "") != backup || backup && !fsx.IsFile(repaired.Backup) || len(malformedBackups(path)) != kept {
				t.Fatalf("RepairDeclared(backup=%v) kept %q and backups %v", backup, repaired.Backup, malformedBackups(path))
			}
			reconcileCurrent(t, path)
			if got := rawCount(t, path, `SELECT COUNT(*) FROM messages`); got != 10 {
				t.Fatalf("repaired message count = %d, want 10", got)
			}
			if identityOf(t, path) != before {
				t.Fatal("repair replaced file instead of promoting pages in place")
			}
			if after, _ := journalOf(t.Context(), path); after != mode || repaired.JournalBefore != mode {
				t.Fatalf("journal mode changed from %q to %q (recorded %q)", mode, after, repaired.JournalBefore)
			}
			if _, ok := latched(path); ok {
				t.Fatal("repaired file remained latched as corrupt")
			}
			for _, left := range append([]string{path + reconcileScratch}, sqlitex.Journals(path+reconcileScratch)...) {
				if fsx.Lexists(left) {
					t.Fatalf("scratch file left behind: %s", left)
				}
			}
			sum := fileSum(t, path)
			again, err := (admin{st}).RepairDeclared(t.Context(), backup)
			if err != nil || !again.Repaired || again.Strategy != "already_healthy" || again.Backup != "" {
				t.Fatalf("second RepairDeclared = %+v, %v", again, err)
			}
			if fileSum(t, path) != sum {
				t.Fatal("repair of current schema modified the file")
			}
		})
	}
}

// Verify RepairDeclared leaves up-to-date files (with or without history rows) byte-identical without backups.
func TestRepairDeclaredLeavesACurrentFileAsItIs(t *testing.T) {
	t.Parallel()
	for _, history := range []bool{true, false} {
		t.Run(strconv.FormatBool(history), func(t *testing.T) {
			st, path, _ := repairFixture(t)
			if !history {
				rawRun(t, path, `DELETE FROM messages`, `DELETE FROM sessions`)
			}
			sum := fileSum(t, path)
			repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
			if err != nil || !repaired.Repaired || repaired.Strategy != "already_healthy" || repaired.Backup != "" {
				t.Fatalf("RepairDeclared = %+v, %v", repaired, err)
			}
			if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 {
				t.Fatal("repair of current database modified or backed up the file")
			}
		})
	}
}

// Verify RepairDeclared refuses to recreate missing core history tables and leaves the file untouched.
func TestRepairDeclaredNeverMakesTheHistoryAgainEmpty(t *testing.T) {
	t.Parallel()
	for _, table := range historyTables {
		t.Run(table, func(t *testing.T) {
			st, path, _ := repairFixture(t)
			rawRun(t, path, `DROP TABLE `+table)
			sum := fileSum(t, path)
			repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
			if err != nil || repaired.Repaired || !strings.Contains(repaired.Failure, "the table "+table) ||
				!strings.Contains(repaired.Failure, "which holds its history") || !strings.Contains(repaired.Failure, "Rescue in /storage") {
				t.Fatalf("repair without %s returned %+v, %v", table, repaired, err)
			}
			if fileSum(t, path) != sum || fsx.Lexists(path+reconcileScratch) || len(malformedBackups(path)) != 0 {
				t.Fatal("refused repair modified file, created backup, or left scratch copy")
			}
		})
	}
}

// Verify refused declarative repairs (held write lock, failed backup, incompatible schema) leave the file unchanged.
func TestRepairDeclaredRefusalsPreserveTheFile(t *testing.T) {
	t.Parallel()
	unchanged := func(t *testing.T, path string, sum [32]byte) {
		t.Helper()
		if fileSum(t, path) != sum || fsx.Lexists(path+reconcileScratch) {
			t.Fatal("refused repair modified file or left scratch copy")
		}
	}
	t.Run("held", func(t *testing.T) {
		st, path, _ := repairFixture(t)
		reconcileLag(t, path)
		sum := fileSum(t, path)
		let := reconcileHeld(t, path)
		repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
		if !errors.Is(err, fault.ErrContention) || repaired.Repaired || repaired.Backup != "" {
			t.Fatalf("repair of contended file = %+v, %v", repaired, err)
		}
		let()
		unchanged(t, path, sum)
	})
	t.Run("backup", func(t *testing.T) {
		st, path, _ := repairFixture(t)
		reconcileLag(t, path)
		sum := fileSum(t, path)
		db, err := sql.Open("sqlite", "file::memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		other := &store{db: db, path: path, config: st.config}
		other.holding(path)
		repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
		if err != nil || repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "backup failed") {
			t.Fatalf("repair with failed backup = %+v, %v", repaired, err)
		}
		unchanged(t, path, sum)
		runtime.KeepAlive(other)
	})
	t.Run("layout", func(t *testing.T) {
		st, path, _ := repairFixture(t)
		rawRun(t, path, `DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`)
		sum := fileSum(t, path)
		repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
		if err != nil || repaired.Repaired || !strings.Contains(repaired.Failure, "incompatible schema") {
			t.Fatalf("repair of incompatible schema = %+v, %v", repaired, err)
		}
		unchanged(t, path, sum)
	})
}

// Verify reshape rolls back and rejects copies missing history tables or containing incompatible schemas.
func TestReshapeRefusesACopyItCantMend(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	lost := reconcileCopy(t, path, "lost.db")
	rawRun(t, lost, `DROP TABLE messages`)
	if failure := st.reshape(t.Context(), lost); !strings.Contains(failure, "the table messages, which holds its history") {
		t.Fatalf("copy without messages returned %q", failure)
	}
	if rawCount(t, lost, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'messages'`) != 0 {
		t.Fatal("reshape unexpectedly recreated messages table on copy")
	}
	other := reconcileCopy(t, path, "other.db")
	rawRun(t, other, `DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`, `DROP INDEX idx_obligations_state`)
	if failure := st.reshape(t.Context(), other); !strings.Contains(failure, "cannot add missing tables") {
		t.Fatalf("incompatible schema copy returned %q", failure)
	}
	if rawCount(t, other, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_obligations_state'`) != 0 {
		t.Fatal("failed reshape committed partial changes to copy")
	}
	lagging := reconcileCopy(t, path, "lagging.db")
	reconcileLag(t, lagging)
	if failure := st.reshape(t.Context(), lagging); failure != "" {
		t.Fatalf("lagging copy returned unexpected failure %q", failure)
	}
	reconcileCurrent(t, lagging)
}

// Verify redeclare reports progress and backup details on success and explains unchanged failures.
func TestRedeclareTellsWhatTheRepairDid(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) }
	if err := st.redeclare(t.Context(), path, true, false, progress); err != nil {
		t.Fatal(err)
	}
	told := strings.Join(said, "\n")
	if !strings.Contains(told, how(reconcileStrategy)) || !strings.Contains(told, "Backed up the database to") ||
		!strings.Contains(told, "1 session") {
		t.Fatalf("redeclare progress = %q", said)
	}
	reconcileCurrent(t, path)
	rawRun(t, path, `DROP TABLE sessions`)
	err := st.redeclare(t.Context(), path, false, false, progress)
	if err == nil || !strings.Contains(err.Error(), "Repair failed") || !strings.Contains(err.Error(), "which holds its history") ||
		!strings.Contains(err.Error(), "The database was not changed.") {
		t.Fatalf("redeclare without sessions = %v", err)
	}
}

// Verify ReconcileForBrowse updates missing schema objects in place once, releases the lock record,
// and becomes a no-op once current.
func TestReconcileForBrowseCatchesUpALaggingFile(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	before := identityOf(t, path)
	a := admin{st}
	caught, err := a.ReconcileForBrowse(t.Context())
	if err != nil || !caught {
		t.Fatalf("ReconcileForBrowse = %v, %v, want true, nil", caught, err)
	}
	reconcileCurrent(t, path)
	if got := rawCount(t, path, `SELECT COUNT(*) FROM messages`); got != 10 {
		t.Fatalf("reconciled message count = %d, want 10", got)
	}
	if identityOf(t, path) != before {
		t.Fatal("ReconcileForBrowse replaced file inode")
	}
	if record := reconcileRecord(t, path); record != "" {
		t.Fatalf("first-open lock retained record %q after browse", record)
	}
	sum := fileSum(t, path)
	if again, err := a.ReconcileForBrowse(t.Context()); err != nil || again {
		t.Fatalf("second ReconcileForBrowse = %v, %v, want false, nil", again, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("ReconcileForBrowse modified an up-to-date file")
	}
}

// Verify ReconcileForBrowse refuses missing history tables and incompatible schemas without modifying files.
func TestReconcileForBrowseLeavesLossAndOtherLayoutsAlone(t *testing.T) {
	for _, c := range []struct {
		name       string
		statements []string
		words      []string
	}{
		{"history", []string{`DROP TABLE messages`}, []string{"the table messages, which holds its history", "Rescue in /storage"}},
		{"layout", []string{`DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`},
			[]string{"incompatible schema", "nothing was changed", "Repair in /storage"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, path, _ := repairFixture(t)
			rawRun(t, path, c.statements...)
			sum := fileSum(t, path)
			caught, err := (admin{st}).ReconcileForBrowse(t.Context())
			drift, ok := errors.AsType[*fault.Drift](err)
			if caught || !ok || drift.Owned || !errors.Is(err, fault.ErrDrift) {
				t.Fatalf("ReconcileForBrowse = %v, %v", caught, err)
			}
			for _, word := range c.words {
				if !strings.Contains(err.Error(), word) {
					t.Errorf("error %q missing %q", err, word)
				}
			}
			if fileSum(t, path) != sum {
				t.Fatal("refused ReconcileForBrowse modified the file")
			}
		})
	}
}

// Verify ReconcileForBrowse rejects corrupt lagging databases, latches the corruption, and avoids writes.
func TestReconcileForBrowseRefusesADamagedLaggingFile(t *testing.T) {
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	reconcileLag(t, path)
	sum := fileSum(t, path)
	for range 2 {
		caught, err := (admin{st}).ReconcileForBrowse(t.Context())
		if caught || !errors.Is(err, fault.ErrCorrupt) || !strings.Contains(err.Error(), path) {
			t.Fatalf("ReconcileForBrowse on corrupt file = %v, %v", caught, err)
		}
		if _, ok := latched(path); !ok {
			t.Fatal("detected corruption was not latched")
		}
	}
	if fileSum(t, path) != sum {
		t.Fatal("ReconcileForBrowse wrote to corrupt file")
	}
}

// Verify ReconcileForBrowse reports read-only files clearly (unless running as root).
func TestReconcileForBrowseNamesAFileItCantWrite(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	// Restore write permission before TempDir cleanup.
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	sum := fileSum(t, path)
	caught, err := (admin{st}).ReconcileForBrowse(t.Context())
	if access(path) == nil {
		if err != nil || !caught {
			t.Fatalf("privileged ReconcileForBrowse = %v, %v", caught, err)
		}
		return
	}
	if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), path) ||
		!strings.Contains(err.Error(), "nothing was changed") || strings.Contains(strings.ToLower(err.Error()), "restart") {
		t.Fatalf("read-only ReconcileForBrowse = %v, %v", caught, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("refused ReconcileForBrowse modified the file")
	}
}

// Verify timed-out scan signatures are cached across polls, recommend Repair in /storage rather than
// claiming another process owns the file, and invalidate once the database changes.
func TestReconcileForBrowseRemembersAScanThatRanPastItsBudget(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	a := admin{st}
	// Baseline SchemaDrift should leave directory state clean.
	if _, err := a.SchemaDrift(t.Context()); err != nil {
		t.Fatal(err)
	}
	key := fsx.Resolved(path)
	browseScans.Lock()
	browseScans.slow[key] = signatureOf(path)
	browseScans.Unlock()
	t.Cleanup(func() {
		browseScans.Lock()
		delete(browseScans.slow, key)
		browseScans.Unlock()
	})
	sum := fileSum(t, path)
	for range 2 {
		caught, err := a.ReconcileForBrowse(t.Context())
		drift, ok := errors.AsType[*fault.Drift](err)
		if caught || !ok || drift.Owned || !strings.Contains(err.Error(), "too large to verify") ||
			!strings.Contains(err.Error(), "Repair in /storage") || !strings.Contains(err.Error(), "Nothing was changed") ||
			strings.Contains(err.Error(), "active icebath process") {
			t.Fatalf("budget-exceeded ReconcileForBrowse = %v, %v", caught, err)
		}
	}
	if fileSum(t, path) != sum {
		t.Fatal("budget-refused browse modified the file")
	}
	rawRun(t, path, `INSERT INTO state_meta (key, value) VALUES ('reconcile_test_touch', hex(randomblob(20000)))`)
	if caught, err := a.ReconcileForBrowse(t.Context()); err != nil || !caught {
		t.Fatalf("ReconcileForBrowse after file modification = %v, %v", caught, err)
	}
	reconcileCurrent(t, path)
}

// Verify browseBudget stops scans and catch-up mutations when expired and surfaces index corruption.
func TestBrowseBudgetBoundsTheScanAndTheCatchUp(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	ctx := t.Context()
	if problem, err := integrityProblem(ctx, path, newBrowseBudget(time.Minute)); err != nil || problem != "" {
		t.Fatalf("healthy file problem = %q, %v", problem, err)
	}
	reconcileLag(t, path)
	sum := fileSum(t, path)
	spent := browseBudget{deadline: time.Now().Add(-time.Second)}
	if _, err := integrityProblem(ctx, path, spent); !errors.Is(err, errOverBudget) {
		t.Fatalf("expired integrityProblem returned %v, want errOverBudget", err)
	}
	if err := st.applyAdditive(ctx, path, spent); !errors.Is(err, errOverBudget) {
		t.Fatalf("expired applyAdditive returned %v, want errOverBudget", err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("expired budget step modified the file")
	}
	if spent.busy() != browseFloor || spent.check() == nil {
		t.Fatalf("expired busy() = %s, check() = %v", spent.busy(), spent.check())
	}
	if err := st.applyAdditive(ctx, path, newBrowseBudget(time.Minute)); err != nil {
		t.Fatal(err)
	}
	reconcileCurrent(t, path)
	staleTreeIndex(t, path, "idx_messages_session")
	if problem, err := integrityProblem(ctx, path, newBrowseBudget(time.Minute)); err != nil || !strings.Contains(problem, "idx_messages_session") {
		t.Fatalf("corrupt index problem = %q, %v", problem, err)
	}
}

// Verify unusable first-open or maintenance lock paths fail with a named error without modifying the database.
func TestReconcileForBrowseRefusesAnUnusableLock(t *testing.T) {
	for _, c := range []struct{ suffix, noun string }{{firstOpenLock, firstOpenNoun}, {housekeepingLock, maintenanceNoun}} {
		t.Run(c.noun, func(t *testing.T) {
			st, path, _ := repairFixture(t)
			reconcileLag(t, path)
			if err := os.Remove(path + c.suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.Mkdir(path+c.suffix, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path+c.suffix, "kept"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := fileSum(t, path)
			caught, err := (admin{st}).ReconcileForBrowse(t.Context())
			if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), c.noun+" cannot be used") ||
				!strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("unusable %s returned %v, %v", c.noun, caught, err)
			}
			if fileSum(t, path) != sum {
				t.Fatalf("browse with unusable %s modified file", c.noun)
			}
		})
	}
}

// Verify browse reconciliation respects the maintenance lock and succeeds after it is released.
func TestReconcileForBrowseWaitsForTheMaintenanceLock(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	sum := fileSum(t, path)
	release, err := fsx.Lock(t.Context(), path+housekeepingLock, 0)
	if err != nil {
		t.Fatalf("failed to acquire maintenance lock: %v", err)
	}
	a := admin{st}
	caught, err := a.ReconcileForBrowse(t.Context())
	if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), "Maintenance is running") ||
		!strings.Contains(err.Error(), "nothing was changed") {
		release()
		t.Fatalf("contended maintenance lock returned %v, %v", caught, err)
	}
	release()
	if fileSum(t, path) != sum {
		t.Fatal("browse behind maintenance lock modified file")
	}
	if caught, err := a.ReconcileForBrowse(t.Context()); err != nil || !caught {
		t.Fatalf("browse after maintenance release = %v, %v", caught, err)
	}
	reconcileCurrent(t, path)
}

// Verify takeFirstOpen shares the sqlitex.FirstOpen lock, records PID and purpose while held, and clears on release.
func TestBrowseReservationIsTheFirstOpenLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	release, held, err := takeFirstOpen(path)
	if err != nil || !held {
		t.Fatalf("takeFirstOpen = %v, %v", held, err)
	}
	if record := reconcileRecord(t, path); record != strconv.Itoa(os.Getpid())+" "+sessions.BrowseReconcilePurpose {
		t.Fatalf("lock record = %q", record)
	}
	if _, again, err := takeFirstOpen(path); err != nil || again {
		t.Fatalf("concurrent takeFirstOpen = %v, %v", again, err)
	}
	opened := true
	if err := sqlitex.FirstOpen(path, 0, func(locked bool) error { opened = locked; return nil }); err != nil || opened {
		t.Fatal("sqlitex.FirstOpen succeeded while browse lock held")
	}
	release()
	release()
	if record := reconcileRecord(t, path); record != "" {
		t.Fatalf("lock record after release = %q, want empty", record)
	}
	if err := sqlitex.FirstOpen(path, 0, func(locked bool) error { opened = locked; return nil }); err != nil || !opened {
		t.Fatal("sqlitex.FirstOpen failed after browse lock released")
	}
}

// Verify icebathHolder identifies live registered processes and icebath executables while ignoring non-icebath readers.
func TestBrowseOwnerIsARunningIcebath(t *testing.T) {
	t.Parallel()
	scope := holdScope{live: map[int]bool{4242: true}}
	for _, c := range []struct {
		pid  int
		argv []string
		want bool
	}{
		{4242, nil, true},
		{4242, []string{"/usr/bin/sqlite3", "state.db"}, true},
		{5151, []string{"/opt/bin/icebath", "server"}, true},
		{5151, []string{"/opt/bin/ICEBATH.exe"}, true},
		{5151, []string{"/usr/bin/sqlite3", "state.db"}, false},
		{5151, nil, false},
	} {
		if got := icebathHolder(scope, c.pid, c.argv); got != c.want {
			t.Errorf("pid %d running %v owns the file: %v, want %v", c.pid, c.argv, got, c.want)
		}
	}
}

// Verify lostHistory only triggers when core history tables are missing alongside other existing store tables.
func TestLostHistoryNeedsTheOtherTables(t *testing.T) {
	t.Parallel()
	want, err := declare(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	all := make([]string, 0, len(want.Tables))
	for _, name := range slices.Sorted(maps.Keys(want.Tables)) {
		all = append(all, want.Tables[name].Name)
	}
	if lost := lostHistory(want, sqlitex.Plan{Missing: all}); lost != nil {
		t.Fatalf("fresh file reported lostHistory %v", lost.missing)
	}
	if lost := lostHistory(want, sqlitex.Plan{Missing: []string{"telegram_topic_modes"}}); lost != nil {
		t.Fatalf("file missing non-history table reported lostHistory %v", lost.missing)
	}
	lost := lostHistory(want, sqlitex.Plan{Missing: []string{"messages", "sessions", "telegram_topic_modes"}})
	if lost == nil || !slices.Equal(lost.missing, historyTables) || !strings.Contains(lost.Error(), "the tables sessions and messages, which "+
		"hold its history") {
		t.Fatalf("missing history reported %+v", lost)
	}
	if named := historyNamed([]string{"sessions"}); named != "the table sessions, which holds its history" {
		t.Fatalf("historyNamed([sessions]) = %q", named)
	}
}

// Verify store open rejects moving aside a held database missing sessions, and quarantines it safely once uncontended.
func TestOpenMovesAsideAFileThatLostItsHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	id := madeSession(t, st)
	exec := storeExec(t, st)
	for i := range 3 {
		exec(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', ?, ?, ?)`, id, "kept message",
			float64(i+1), "lost-uid-"+strconv.Itoa(i))
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unlatch(path) })
	rawRun(t, path, `DROP TABLE sessions`)
	again, _ := openTestStore(t, dir)
	let := reconcileHeld(t, path)
	if _, err := again.open(t.Context()); !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), "the table sessions") {
		t.Fatalf("open on held database without sessions returned %v", err)
	}
	let()
	if rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`) != 0 ||
		rawCount(t, path, `SELECT COUNT(*) FROM messages`) != 3 {
		t.Fatal("refused open modified the file")
	}
	madeSession(t, again)
	aside, err := filepath.Glob(path + "." + lostKind + "-*.bak")
	if err != nil || len(aside) != 1 {
		t.Fatalf("quarantined files = %v, %v", aside, err)
	}
	if got := rawCount(t, aside[0], `SELECT COUNT(*) FROM messages`); got != 3 {
		t.Fatalf("quarantined database message count = %d, want 3", got)
	}
	if rawCount(t, path, `SELECT COUNT(*) FROM sessions`) != 1 || rawCount(t, path, `SELECT COUNT(*) FROM messages`) != 0 {
		t.Fatal("fresh replacement database not initialized cleanly")
	}
}
