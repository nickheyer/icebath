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

// reconcileLag takes from the database at path a declared table, a declared index and a declared column, the drift of a file that an
// older layout wrote
func reconcileLag(t *testing.T, path string) {
	t.Helper()
	rawRun(t, path, `DROP TABLE telegram_topic_modes`, `DROP INDEX idx_obligations_state`,
		`ALTER TABLE delivery_obligations DROP COLUMN last_error`)
}

// reconcileCurrent fails the test unless the database at path has every table, column and index that reconcileLag takes
func reconcileCurrent(t *testing.T, path string) {
	t.Helper()
	if reason, _, err := fileDrift(t.Context(), path); err != nil || reason != "" {
		t.Fatalf("the file still drifts by %q, %v", reason, err)
	}
	for _, name := range []string{"telegram_topic_modes", "idx_obligations_state"} {
		if rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name) != 1 {
			t.Errorf("%s is missing", name)
		}
	}
	if rawCount(t, path, `SELECT COUNT(*) FROM pragma_table_info('delivery_obligations') WHERE name = 'last_error'`) != 1 {
		t.Error("the column delivery_obligations.last_error is missing")
	}
}

// reconcileCopy copies the database at path through SQLite to a new file beside it and returns the copy
func reconcileCopy(t *testing.T, path, name string) string {
	t.Helper()
	copied := filepath.Join(filepath.Dir(path), name)
	if err := sqlitex.Copy(t.Context(), path, copied, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	return copied
}

// reconcileHeld opens a connection of its own to the database at path that holds the write lock until the test ends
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

// reconcileRecord returns what the lock file of the first-open lock of the database at path records, read past the pad byte that a
// holder on Windows locks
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

// The drift read names each table and column a lagging file lacks and reads a current file as current, on a connection that never
// changes the file (upstream schema_drift_reason)
func TestSchemaDriftNamesWhatTheFileLacksWithoutChangingIt(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	a := admin{st}
	if reason, err := a.SchemaDrift(t.Context()); err != nil || reason != "" {
		t.Fatalf("a current file drifts by %q, %v", reason, err)
	}
	reconcileLag(t, path)
	sum := fileSum(t, path)
	reason, err := a.SchemaDrift(t.Context())
	if err != nil || !strings.Contains(reason, "the table telegram_topic_modes is missing") ||
		!strings.Contains(reason, "the column delivery_obligations.last_error is missing") {
		t.Fatalf("a lagging file drifts by %q, %v", reason, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("the drift read changed the file")
	}
	if again, err := (admin{&store{config: st.config}}).SchemaDrift(t.Context()); err != nil || again != reason {
		t.Fatalf("a store that never opened the file read its drift as %q, %v", again, err)
	}
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, _, err := fileDrift(t.Context(), missing); !errors.Is(err, fault.ErrPersistence) || fsx.Lexists(missing) {
		t.Fatalf("a missing file answered %v, or the read made it", err)
	}
}

// The declarative repair adds what a lagging file lacks on a copy and writes the copy over the file, which keeps its identity, its
// history and its journal mode, with a forensic copy only when one is asked for, and no working copy left beside it. A second repair finds
// the file as an open leaves it and changes nothing (upstream test_explicit_repair_restores_readonly_history and
// test_repair_restores_missing_indexed_column)
func TestRepairDeclaredCatchesUpALaggingFile(t *testing.T) {
	t.Parallel()
	for _, backup := range []bool{true, false} {
		t.Run(strconv.FormatBool(backup), func(t *testing.T) {
			st, path, _ := repairFixture(t)
			reconcileLag(t, path)
			before := identityOf(t, path)
			mode, _ := journalOf(t.Context(), path)
			latch(path, "the test latched it")
			repaired, err := (admin{st}).RepairDeclared(t.Context(), backup)
			if err != nil || !repaired.Repaired || repaired.Strategy != reconcileStrategy || repaired.Failure != "" {
				t.Fatalf("the repair answered %+v, %v", repaired, err)
			}
			kept := 0
			if backup {
				kept = 1
			}
			if (repaired.Backup != "") != backup || backup && !fsx.IsFile(repaired.Backup) || len(malformedBackups(path)) != kept {
				t.Fatalf("a repair with backup %v kept %q and the copies %v", backup, repaired.Backup, malformedBackups(path))
			}
			reconcileCurrent(t, path)
			if got := rawCount(t, path, `SELECT COUNT(*) FROM messages`); got != 10 {
				t.Fatalf("the repaired file holds %d messages, want 10", got)
			}
			if identityOf(t, path) != before {
				t.Fatal("the repair replaced the file instead of writing its pages")
			}
			if after, _ := journalOf(t.Context(), path); after != mode || repaired.JournalBefore != mode {
				t.Fatalf("the journal mode went from %q to %q, and the repair said %q", mode, after, repaired.JournalBefore)
			}
			if _, ok := latched(path); ok {
				t.Fatal("the repaired file is still latched as damaged")
			}
			for _, left := range append([]string{path + reconcileScratch}, sqlitex.Journals(path+reconcileScratch)...) {
				if fsx.Lexists(left) {
					t.Fatalf("the working copy %s is left beside the file", left)
				}
			}
			sum := fileSum(t, path)
			again, err := (admin{st}).RepairDeclared(t.Context(), backup)
			if err != nil || !again.Repaired || again.Strategy != "already_healthy" || again.Backup != "" {
				t.Fatalf("a second repair answered %+v, %v", again, err)
			}
			if fileSum(t, path) != sum {
				t.Fatal("a repair of a file of the declared layout changed it")
			}
		})
	}
}

// A file of the declared layout, with history or without, is answered as already healthy and left byte for byte as it was, with no copy
// made (upstream test_canonical_store_is_unchanged)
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
				t.Fatalf("the repair answered %+v, %v", repaired, err)
			}
			if fileSum(t, path) != sum || len(malformedBackups(path)) != 0 {
				t.Fatal("the repair of a current file changed it or copied it")
			}
		})
	}
}

// A file that lacks a table that holds its history is a loss, not drift: the repair adds nothing, the file stays byte for byte as it was
// and no working copy is left (upstream test_missing_history_table_is_not_recreated_as_empty)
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
				t.Fatalf("the repair of a file without %s answered %+v, %v", table, repaired, err)
			}
			if fileSum(t, path) != sum || fsx.Lexists(path+reconcileScratch) || len(malformedBackups(path)) != 0 {
				t.Fatal("the refused repair changed the file, copied it or left a working copy")
			}
		})
	}
}

// Each refusal of the declarative repair leaves the file byte for byte as it was with no working copy: another connection holding the
// file, a forensic copy that is refused, and a table of another layout, which adding tables and columns can't mend (upstream
// test_refused_reconciliation_preserves_original, its owner and backup cases)
func TestRepairDeclaredRefusalsPreserveTheFile(t *testing.T) {
	t.Parallel()
	unchanged := func(t *testing.T, path string, sum [32]byte) {
		t.Helper()
		if fileSum(t, path) != sum || fsx.Lexists(path+reconcileScratch) {
			t.Fatal("a refused repair changed the file or left a working copy")
		}
	}
	t.Run("held", func(t *testing.T) {
		st, path, _ := repairFixture(t)
		reconcileLag(t, path)
		sum := fileSum(t, path)
		let := reconcileHeld(t, path)
		repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
		if !errors.Is(err, fault.ErrContention) || repaired.Repaired || repaired.Backup != "" {
			t.Fatalf("a repair of a held file answered %+v, %v", repaired, err)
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
		if err != nil || repaired.Repaired || repaired.Backup != "" || !strings.Contains(repaired.Failure, "backup was refused") {
			t.Fatalf("a repair whose backup was refused answered %+v, %v", repaired, err)
		}
		unchanged(t, path, sum)
		runtime.KeepAlive(other)
	})
	t.Run("layout", func(t *testing.T) {
		st, path, _ := repairFixture(t)
		rawRun(t, path, `DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`)
		sum := fileSum(t, path)
		repaired, err := (admin{st}).RepairDeclared(t.Context(), true)
		if err != nil || repaired.Repaired || !strings.Contains(repaired.Failure, "another layout") {
			t.Fatalf("a repair of a file of another layout answered %+v, %v", repaired, err)
		}
		unchanged(t, path, sum)
	})
}

// The working copy is checked again inside its own transaction: a copy that lost a table that holds the history is never brought into
// the layout, and a copy whose layout can't be reached by adding tables and columns is refused with what stopped it, the copy rolled
// back (upstream test_snapshot_history_loss_is_not_promoted and the ddl case of test_refused_reconciliation_preserves_original)
func TestReshapeRefusesACopyItCantMend(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	lost := reconcileCopy(t, path, "lost.db")
	rawRun(t, lost, `DROP TABLE messages`)
	if failure := st.reshape(t.Context(), lost); !strings.Contains(failure, "the table messages, which holds its history") {
		t.Fatalf("a copy without its messages answered %q", failure)
	}
	if rawCount(t, lost, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'messages'`) != 0 {
		t.Fatal("the reshape made the messages table again on the copy")
	}
	other := reconcileCopy(t, path, "other.db")
	rawRun(t, other, `DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`, `DROP INDEX idx_obligations_state`)
	if failure := st.reshape(t.Context(), other); !strings.Contains(failure, "could not be added") {
		t.Fatalf("a copy of another layout answered %q", failure)
	}
	if rawCount(t, other, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_obligations_state'`) != 0 {
		t.Fatal("a reshape that failed kept part of its work on the copy")
	}
	lagging := reconcileCopy(t, path, "lagging.db")
	reconcileLag(t, lagging)
	if failure := st.reshape(t.Context(), lagging); failure != "" {
		t.Fatalf("a lagging copy answered %q", failure)
	}
	reconcileCurrent(t, lagging)
}

// The repair task path of the declarative repair says what it did, keeps the backup it names, and words a failure with the file named
// unchanged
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
		t.Fatalf("the repair said %q", said)
	}
	reconcileCurrent(t, path)
	rawRun(t, path, `DROP TABLE sessions`)
	err := st.redeclare(t.Context(), path, false, false, progress)
	if err == nil || !strings.Contains(err.Error(), "The repair failed") || !strings.Contains(err.Error(), "which holds its history") ||
		!strings.Contains(err.Error(), "The database was not changed.") {
		t.Fatalf("a repair of a file without its sessions answered %v", err)
	}
}

// A browse catches a lagging file up in place once: the file keeps its identity and its history, gets every missing table, column and
// index, and the first-open lock it held keeps no record after it. A second browse finds the file current and changes nothing
func TestReconcileForBrowseCatchesUpALaggingFile(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	before := identityOf(t, path)
	a := admin{st}
	caught, err := a.ReconcileForBrowse(t.Context())
	if err != nil || !caught {
		t.Fatalf("the browse of a lagging file answered %v, %v", caught, err)
	}
	reconcileCurrent(t, path)
	if got := rawCount(t, path, `SELECT COUNT(*) FROM messages`); got != 10 {
		t.Fatalf("the caught up file holds %d messages, want 10", got)
	}
	if identityOf(t, path) != before {
		t.Fatal("the browse replaced the file")
	}
	if record := reconcileRecord(t, path); record != "" {
		t.Fatalf("the first-open lock keeps the record %q after the browse", record)
	}
	sum := fileSum(t, path)
	if again, err := a.ReconcileForBrowse(t.Context()); err != nil || again {
		t.Fatalf("a browse of a current file answered %v, %v", again, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("a browse of a current file changed it")
	}
}

// A browse refuses, as drift that names its remedy and with the file byte for byte as it was, a file that lacks a table that holds its
// history and a file of another layout
func TestReconcileForBrowseLeavesLossAndOtherLayoutsAlone(t *testing.T) {
	for _, c := range []struct {
		name       string
		statements []string
		words      []string
	}{
		{"history", []string{`DROP TABLE messages`}, []string{"the table messages, which holds its history", "Rescue in /storage"}},
		{"layout", []string{`DROP TABLE telegram_topic_modes`, `CREATE TABLE telegram_topic_modes (x TEXT)`},
			[]string{"another layout", "nothing was changed", "Repair in /storage"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, path, _ := repairFixture(t)
			rawRun(t, path, c.statements...)
			sum := fileSum(t, path)
			caught, err := (admin{st}).ReconcileForBrowse(t.Context())
			drift, ok := errors.AsType[*fault.Drift](err)
			if caught || !ok || drift.Owned || !errors.Is(err, fault.ErrDrift) {
				t.Fatalf("the browse answered %v, %v", caught, err)
			}
			for _, word := range c.words {
				if !strings.Contains(err.Error(), word) {
					t.Errorf("the refusal %q lacks %q", err, word)
				}
			}
			if fileSum(t, path) != sum {
				t.Fatal("the refused browse changed the file")
			}
		})
	}
}

// A browse of a lagging file that is damaged as well writes nothing: the integrity scan finds the damage, the file is latched as damaged,
// and the refusal is damage. The next browse refuses at once from the latch
func TestReconcileForBrowseRefusesADamagedLaggingFile(t *testing.T) {
	st, path, _ := repairFixture(t)
	staleTreeIndex(t, path, "idx_messages_session")
	reconcileLag(t, path)
	sum := fileSum(t, path)
	for range 2 {
		caught, err := (admin{st}).ReconcileForBrowse(t.Context())
		if caught || !errors.Is(err, fault.ErrCorrupt) || !strings.Contains(err.Error(), path) {
			t.Fatalf("the browse of a damaged lagging file answered %v, %v", caught, err)
		}
		if _, ok := latched(path); !ok {
			t.Fatal("the damage the scan found is not latched")
		}
	}
	if fileSum(t, path) != sum {
		t.Fatal("the browse wrote into a damaged file")
	}
}

// A browse of a file or folder this user can't write names the permissions and the file and writes nothing. A user who writes every
// file, as root does, gets the catch-up (upstream test_read_only_lagging_store_gets_a_permissions_message)
func TestReconcileForBrowseNamesAFileItCantWrite(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	// The folder is removed after the test, which a read-only file stops on some systems
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	sum := fileSum(t, path)
	caught, err := (admin{st}).ReconcileForBrowse(t.Context())
	if access(path) == nil {
		if err != nil || !caught {
			t.Fatalf("a user who writes every file answered %v, %v", caught, err)
		}
		return
	}
	if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), path) ||
		!strings.Contains(err.Error(), "nothing was changed") || strings.Contains(strings.ToLower(err.Error()), "start it again") {
		t.Fatalf("the browse of a read-only file answered %v, %v", caught, err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("the refused browse changed the file")
	}
}

// A scan that ran past its budget is kept for the signature of the file: a browse that polls the same file refuses at once without a
// scan, names the repair that has no time limit and never a running icebath, and changes nothing. A write moves the signature, so the
// next browse scans the file again and catches it up (upstream test_slow_integrity_scan_is_bounded_and_not_repeated_on_every_poll and
// test_budget_refusal_on_unowned_store_names_repair_not_a_gateway)
func TestReconcileForBrowseRemembersAScanThatRanPastItsBudget(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	a := admin{st}
	// A read leaves the files beside the database as every later read finds them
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
		if caught || !ok || drift.Owned || !strings.Contains(err.Error(), "too large to check") ||
			!strings.Contains(err.Error(), "Repair in /storage") || !strings.Contains(err.Error(), "nothing was changed") ||
			strings.Contains(err.Error(), "running icebath") {
			t.Fatalf("a browse of a file whose scan ran out answered %v, %v", caught, err)
		}
	}
	if fileSum(t, path) != sum {
		t.Fatal("a browse refused for its budget changed the file")
	}
	rawRun(t, path, `INSERT INTO state_meta (key, value) VALUES ('reconcile_test_touch', hex(randomblob(20000)))`)
	if caught, err := a.ReconcileForBrowse(t.Context()); err != nil || !caught {
		t.Fatalf("a browse of the changed file answered %v, %v", caught, err)
	}
	reconcileCurrent(t, path)
}

// A spent budget stops the integrity scan and the catch-up before they change anything, a budget that lasts lets the catch-up add what
// the file lacks in one transaction, and the scan reports damage as the problem it finds
func TestBrowseBudgetBoundsTheScanAndTheCatchUp(t *testing.T) {
	t.Parallel()
	st, path, _ := repairFixture(t)
	ctx := t.Context()
	if problem, err := integrityProblem(ctx, path, newBrowseBudget(time.Minute)); err != nil || problem != "" {
		t.Fatalf("a sound file has the problem %q, %v", problem, err)
	}
	reconcileLag(t, path)
	sum := fileSum(t, path)
	spent := browseBudget{deadline: time.Now().Add(-time.Second)}
	if _, err := integrityProblem(ctx, path, spent); !errors.Is(err, errOverBudget) {
		t.Fatalf("a scan with a spent budget answered %v", err)
	}
	if err := st.applyAdditive(ctx, path, spent); !errors.Is(err, errOverBudget) {
		t.Fatalf("a catch-up with a spent budget answered %v", err)
	}
	if fileSum(t, path) != sum {
		t.Fatal("a step with a spent budget changed the file")
	}
	if spent.busy() != browseFloor || spent.check() == nil {
		t.Fatalf("a spent budget waits %s for a lock", spent.busy())
	}
	if err := st.applyAdditive(ctx, path, newBrowseBudget(time.Minute)); err != nil {
		t.Fatal(err)
	}
	reconcileCurrent(t, path)
	staleTreeIndex(t, path, "idx_messages_session")
	if problem, err := integrityProblem(ctx, path, newBrowseBudget(time.Minute)); err != nil || !strings.Contains(problem, "idx_messages_session") {
		t.Fatalf("a damaged index answered the problem %q, %v", problem, err)
	}
}

// A lock file of either lock the browse takes that can't be used refuses the browse by the lock's name, with nothing changed (upstream
// test_unopenable_lock_on_lagging_store_is_a_named_503)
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
			if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), c.noun+" can't be used") ||
				!strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("a browse behind an unusable %s answered %v, %v", c.noun, caught, err)
			}
			if fileSum(t, path) != sum {
				t.Fatalf("a browse behind an unusable %s changed the file", c.noun)
			}
		})
	}
}

// The browse takes the very lock that the automatic maintenance of the file takes, through fsx.Lock as every holder does: while another
// holder keeps it past the browse budget, the browse refuses as maintenance in progress and changes nothing, and once the lock is let go
// the browse catches the file up
func TestReconcileForBrowseWaitsForTheMaintenanceLock(t *testing.T) {
	st, path, _ := repairFixture(t)
	reconcileLag(t, path)
	sum := fileSum(t, path)
	release, err := fsx.Lock(t.Context(), path+housekeepingLock, 0)
	if err != nil {
		t.Fatalf("the test could not take the maintenance lock: %v", err)
	}
	a := admin{st}
	caught, err := a.ReconcileForBrowse(t.Context())
	if caught || !errors.Is(err, fault.ErrDrift) || !strings.Contains(err.Error(), "Maintenance is running") ||
		!strings.Contains(err.Error(), "changed nothing") {
		release()
		t.Fatalf("a browse behind the held maintenance lock answered %v, %v", caught, err)
	}
	release()
	if fileSum(t, path) != sum {
		t.Fatal("a browse behind the held maintenance lock changed the file")
	}
	if caught, err := a.ReconcileForBrowse(t.Context()); err != nil || !caught {
		t.Fatalf("the browse after the maintenance lock was let go answered %v, %v", caught, err)
	}
	reconcileCurrent(t, path)
}

// The browse holds the very lock every open of the file takes, so no open takes it meanwhile, and the lock file records this process and
// the purpose while it is held and nothing once it is let go
func TestBrowseReservationIsTheFirstOpenLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	release, held, err := takeFirstOpen(path)
	if err != nil || !held {
		t.Fatalf("the lock was not taken: %v", err)
	}
	if record := reconcileRecord(t, path); record != strconv.Itoa(os.Getpid())+" "+sessions.BrowseReconcilePurpose {
		t.Fatalf("the lock file records %q", record)
	}
	if _, again, err := takeFirstOpen(path); err != nil || again {
		t.Fatalf("a second browse took the held lock: %v", err)
	}
	opened := true
	if err := sqlitex.FirstOpen(path, 0, func(locked bool) error { opened = locked; return nil }); err != nil || opened {
		t.Fatal("an open took the first-open lock while the browse held it")
	}
	release()
	release()
	if record := reconcileRecord(t, path); record != "" {
		t.Fatalf("the let go lock file records %q", record)
	}
	if err := sqlitex.FirstOpen(path, 0, func(locked bool) error { opened = locked; return nil }); err != nil || !opened {
		t.Fatal("an open could not take the lock the browse let go")
	}
}

// A holder of the file owns it for a browse when it runs icebath: a live process of the settings folder, or a command line that runs an
// icebath program. A reader that runs another program owns nothing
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

// A file loses its history only when it has tables of the store without one that holds it: a new file has none of the tables, and every
// table missing is a new file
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
		t.Fatalf("a new file lost %v", lost.missing)
	}
	if lost := lostHistory(want, sqlitex.Plan{Missing: []string{"telegram_topic_modes"}}); lost != nil {
		t.Fatalf("a file without one other table lost %v", lost.missing)
	}
	lost := lostHistory(want, sqlitex.Plan{Missing: []string{"messages", "sessions", "telegram_topic_modes"}})
	if lost == nil || !slices.Equal(lost.missing, historyTables) || !strings.Contains(lost.Error(), "the tables sessions and messages, which "+
		"hold its history") {
		t.Fatalf("a file without its history lost %+v", lost)
	}
	if named := historyNamed([]string{"sessions"}); named != "the table sessions, which holds its history" {
		t.Fatalf("one table reads %q", named)
	}
}

// An open that finds the store's tables without the sessions table neither makes it again empty nor opens the file in place: while
// another connection holds the file it refuses with the file untouched, and then it moves the whole file aside, kept for a rescue, and
// starts a new database at the path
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
		t.Fatalf("the open of a held file without its sessions answered %v", err)
	}
	let()
	if rawCount(t, path, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`) != 0 ||
		rawCount(t, path, `SELECT COUNT(*) FROM messages`) != 3 {
		t.Fatal("the refused open changed the file")
	}
	madeSession(t, again)
	aside, err := filepath.Glob(path + "." + lostKind + "-*.bak")
	if err != nil || len(aside) != 1 {
		t.Fatalf("the files moved aside are %v, %v", aside, err)
	}
	if got := rawCount(t, aside[0], `SELECT COUNT(*) FROM messages`); got != 3 {
		t.Fatalf("the file moved aside holds %d messages, want 3", got)
	}
	if rawCount(t, path, `SELECT COUNT(*) FROM sessions`) != 1 || rawCount(t, path, `SELECT COUNT(*) FROM messages`) != 0 {
		t.Fatal("the new database at the path is not the new one")
	}
}
