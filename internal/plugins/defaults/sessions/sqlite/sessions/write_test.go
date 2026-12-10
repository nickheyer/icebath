package sessions

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Reads while holding a memory lock fail with *memlock.UnderLock and succeed once unlocked
// (upstream test_a_sqlite_read_under_the_session_stream_lock_is_caught).
func TestReadUnderAMemoryLockIsCaught(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-read', '1')`)
	stream := memlock.Reentrant("stream")
	stream.Lock()
	_, _, err := st.read(t.Context())
	stream.Unlock()
	if under, ok := errors.AsType[*memlock.UnderLock](err); !ok || under.Operation != "read" || len(under.Sections) == 0 {
		t.Fatalf("read under stream lock returned %v, want *memlock.UnderLock", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-read'`); n != 1 {
		t.Fatalf("read after unlock counted %d rows, want 1", n)
	}
}

// Activity stamps fail quickly with contention when another connection owns the write lock beyond activityPatience.
func TestActivityStampBehindAHeldWriterGivesUpQuickly(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-open', '1')`)
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	started := time.Now()
	err = st.writeWithin(ctx, activityPatience, func(tx *sql.Tx) error {
		ran = true
		return nil
	})
	waited := time.Since(started)
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, fault.ErrContention) || ran {
		t.Fatalf("stamp behind busy writer returned (%v, ran=%v), want ErrContention and ran=false", err, ran)
	}
	if waited >= 5*time.Second {
		t.Fatalf("activity stamp waited %s for writer, expected quick failure", waited)
	}
}

// Waiting past patience for the in-process writer connection owned by maintenance reports contention in this icebath without running fn.
func TestWriterWaitInThisProcessIsContention(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-open', '1')`)
	db, done, err := st.writing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		done()
		t.Fatal(err)
	}
	ran := false
	err = st.writeWithin(ctx, 200*time.Millisecond, func(tx *sql.Tx) error {
		ran = true
		return nil
	})
	conn.Close()
	done()
	if !errors.Is(err, fault.ErrContention) || !errors.Is(err, errWriterBusy) || ran {
		t.Fatalf("write behind busy writer connection returned (%v, ran=%v), want ErrContention/errWriterBusy and ran=false", err, ran)
	}
	if !strings.Contains(err.Error(), "this icebath") {
		t.Errorf("refusal missing process identifier: %q", err.Error())
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-after', '1')`)
}

// Maintenance (writing) rejects quarantined or replaced databases and resumes after repair
// (upstream _optimize_fts).
func TestWritingRefusesAFileTheStoreRefusesWritesTo(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-open', '1')`)
	path := st.path
	t.Cleanup(func() { unlatch(path) })
	latch(path, "database disk image is malformed")
	db, done, err := st.writing(ctx)
	if err == nil {
		done()
		t.Fatalf("maintenance opened writer connection %p on quarantined DB", db)
	}
	if !errors.Is(err, fault.ErrQuarantined) || classify(err) != fault.CauseCorrupt {
		t.Fatalf("maintenance on quarantined DB returned %v", err)
	}
	st.mended(path)
	db, done, err = st.writing(ctx)
	if err != nil {
		t.Fatalf("maintenance on repaired DB failed: %v", err)
	}
	var mode string
	err = db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	done()
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	st.halted = replaced()
	st.mu.Unlock()
	t.Cleanup(func() {
		st.mu.Lock()
		st.halted = nil
		st.mu.Unlock()
	})
	if _, _, err := st.writing(ctx); !errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("maintenance on replaced DB returned %v, want ErrReplaced", err)
	}
}

// Store guards its WAL against sibling closes in this process, releases the guard before writer close, and re-guards on reopen
// (upstream test_holder_survives_stray_close_then_sibling_closes, test_reopened_writer_is_guarded_again,
// test_closing_writer_stays_guarded_until_sqlite_closes).
func TestStoreGuardsTheLogItOpens(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-guard', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("journal mode = %q, want %q", mode, sqliteconfig.WAL)
	}
	guarded := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.guard.Held()
	}
	path := st.path
	if !sqlitex.Guarded() {
		if guarded() {
			t.Fatal("store unexpectedly acquired guard on unsupported platform")
		}
		return
	}
	if !guarded() {
		t.Fatal("store opened DB without WAL guard")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Close left %s (%v): guard prevented WAL cleanup", name, err)
		}
	}
	if guarded() {
		t.Fatal("closed store retained WAL guard")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-reopened', '1')`)
	if !guarded() {
		t.Fatal("reopened store failed to re-acquire WAL guard")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g5f-guard', 'g5f-reopened')`); n != 2 {
		t.Fatalf("reopened store row count = %d, want 2", n)
	}
}

// Readers run concurrently with writes using committed snapshots and reject write statements.
func TestReadersServeBesideAWriteAndRefuseChanges(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-open', '1')`)
	entered, finish, wrote := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		wrote <- st.write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13-pending', '1')`); err != nil {
				return err
			}
			once.Do(func() { close(entered) })
			<-finish
			return nil
		})
	}()
	<-entered
	during := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-pending'`)
	close(finish)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if during != 0 {
		t.Errorf("concurrent read saw %d uncommitted rows", during)
	}
	if after := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-pending'`); after != 1 {
		t.Errorf("post-commit read saw %d rows, want 1", after)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13-reader', '1')`)
	done()
	if err == nil {
		t.Fatal("read connection unexpectedly permitted INSERT")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-reader'`); n != 0 {
		t.Errorf("rejected reader write persisted %d rows", n)
	}
}

// Waiting past patience behind another local write returns contention naming this process, does not run fn,
// and clears the lock-holder entry once committed
// (upstream test_refused_within_patience_and_classified_as_in_process_contention and test_holder_record_is_cleared_after_release).
func TestWriteBehindAnotherWriteOfThisProcessIsContention(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	entered, finish, wrote := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		wrote <- st.write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13b-holder', '1')`); err != nil {
				return err
			}
			once.Do(func() { close(entered) })
			<-finish
			return nil
		})
	}()
	<-entered
	_, recorded := ownerOf(st.path)
	ran := false
	started := time.Now()
	err := st.writeWithin(ctx, 50*time.Millisecond, func(tx *sql.Tx) error {
		ran = true
		return nil
	})
	waited := time.Since(started)
	close(finish)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if !recorded {
		t.Error("active write holder was not recorded")
	}
	if !errors.Is(err, fault.ErrContention) || !errors.Is(err, errWriterBusy) || ran {
		t.Fatalf("write behind local write returned (%v, ran=%v), want ErrContention/errWriterBusy and ran=false", err, ran)
	}
	if classify(err) != fault.CauseLocked || !strings.Contains(err.Error(), "another write in this icebath") {
		t.Errorf("refusal error missing local write detail: %q", err.Error())
	}
	if waited >= 5*time.Second {
		t.Errorf("write with 50ms patience waited %s", waited)
	}
	if _, held := ownerOf(st.path); held {
		t.Error("holder record remained after commit")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-after', '1')`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('k13b-holder', 'k13b-after')`); n != 2 {
		t.Errorf("row count = %d, want 2", n)
	}
}

// Per-attempt busy_timeout is capped at remaining patience (at most writerBusy) and resets to connBusy after write returns.
func TestEachTryWaitsForTheLockOnlyWhatIsLeft(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	busyIn := func(patience time.Duration) int64 {
		t.Helper()
		var busy int64
		if err := st.writeWithin(ctx, patience, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy)
		}); err != nil {
			t.Fatal(err)
		}
		return busy
	}
	if got := busyIn(writePatience); got != writerBusy.Milliseconds() {
		t.Errorf("busy_timeout with patience %s = %d ms, want %d", writePatience, got, writerBusy.Milliseconds())
	}
	if got := busyIn(activityPatience); got <= 0 || got > activityPatience.Milliseconds() {
		t.Errorf("busy_timeout with patience %s = %d ms, out of range", activityPatience, got)
	}
	db, done, err := st.writing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rest int64
	err = db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&rest)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if rest != connBusy.Milliseconds() {
		t.Errorf("restored busy_timeout = %d ms, want %d", rest, connBusy.Milliseconds())
	}
}

// Writes encountering a remote compression lock pause and retry until the lock clears
// (upstream test_a_write_refused_by_a_live_compression_lease_is_replayed).
func TestWriteWaitsOutALiveSummaryLock(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	tries := 0
	err := st.write(ctx, func(tx *sql.Tx) error {
		tries++
		if tries < 3 {
			return fault.CompressionInProgress("k13b-session")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13b-replayed', ?)`, strconv.Itoa(tries))
		return err
	})
	if err != nil || tries != 3 {
		t.Fatalf("write behind compression lock returned %v after %d tries, want nil after 3", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-replayed' AND value = '3'`); n != 1 {
		t.Errorf("row count = %d, want 1", n)
	}
}

// Persistent compression locks time out after more than one attempt without exceeding write patience
// (upstream test_a_lease_still_held_after_the_compression_budget_raises).
func TestWriteGivesUpOnASummaryLockWithinItsPatience(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	tries := 0
	started := time.Now()
	err := st.writeWithin(t.Context(), time.Second, func(tx *sql.Tx) error {
		tries++
		return fault.CompressionInProgress("k13b-session")
	})
	waited := time.Since(started)
	if !errors.Is(err, fault.ErrCompressionInProgress) || tries < 2 {
		t.Fatalf("persistent compression lock returned %v after %d tries, want ErrCompressionInProgress and tries>=2", err, tries)
	}
	if waited >= compressionWait {
		t.Errorf("wait %s exceeded compressionWait %s", waited, compressionWait)
	}
}

// Transient "no more rows available" errors are retried like lock contention, while unrelated non-SQLite errors propagate immediately
// (upstream test_transient_interface_error_is_retried_to_success and test_unrelated_interface_error_propagates_immediately).
func TestWriteRetriesNoMoreRows(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	tries := 0
	err := st.write(ctx, func(tx *sql.Tx) error {
		tries++
		if tries <= 3 {
			return errors.New("no more rows available")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13b-rows', 'ok')`)
		return err
	})
	if err != nil || tries != 4 {
		t.Fatalf("write with transient no-more-rows returned %v after %d tries, want nil after 4", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-rows' AND value = 'ok'`); n != 1 {
		t.Errorf("row count = %d, want 1", n)
	}
	broken := errors.New("bad parameter or other API misuse")
	tries = 0
	err = st.write(ctx, func(tx *sql.Tx) error {
		tries++
		return broken
	})
	if err != broken || tries != 1 {
		t.Errorf("unrelated error returned %v after %d tries, want original error after 1 try", err, tries)
	}
}

// Read-only DB files inside the settings directory are made writable before opening
// (upstream test_sessiondb_selfheals_readonly_db_in_home).
func TestOpenMendsAReadOnlyFileInTheSettingsFolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-before', '1')`)
	path := st.path
	if !fsx.Within(fsx.Resolved(path), fsx.Resolved(st.config.Dir())) {
		t.Fatalf("database %s is outside settings dir %s", path, st.config.Dir())
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, file := range append([]string{path}, sqlitex.Journals(path)...) {
		if err := os.Chmod(file, 0o444); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-after', '1')`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('k13b-before', 'k13b-after')`); n != 2 {
		t.Errorf("repaired DB row count = %d, want 2", n)
	}
	if err := access(path); err != nil {
		t.Errorf("database file remained read-only after open: %v", err)
	}
}

// Read-only parent directories inside the settings directory are made writable before creating the quarantine lock file
// (upstream test_sessiondb_repairs_readonly_dir_before_fresh_db_lock).
func TestOpenMendsAReadOnlyFolderBeforeTheFirstOpenLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	folder := filepath.Join(dir, "k13b")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "sessions.db")
	if err := st.config.Set(sqliteconfig.Path, path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o500); err != nil {
		t.Fatal(err)
	}
	// Restore write permission so t.TempDir cleanup can remove the directory.
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-folder', '1')`)
	if st.path != path {
		t.Fatalf("opened %s, want %s", st.path, path)
	}
	if err := access(folder); err != nil {
		t.Errorf("directory remained read-only after open: %v", err)
	}
	if !fsx.IsFile(path + ".quarantine.lock") {
		t.Error("quarantine lock file was not created in directory")
	}
}

// Read-only DB files outside the settings directory are rejected without modifying file permissions
// (upstream test_sessiondb_actionable_error_outside_home).
func TestOpenRefusesAReadOnlyFileOutsideTheSettingsFolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "sessions.db")
	if err := st.config.Set(sqliteconfig.Path, path); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-outside', '1')`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	// Restore write permission so t.TempDir cleanup can remove the file.
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	// Skip when running as root (permissions do not restrict writes).
	everything := access(path) == nil
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO state_meta (key, value) VALUES ('k13b-refused', '1')`)
		return err
	})
	if everything {
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), "chmod u+rw") || !strings.Contains(err.Error(), path) {
		t.Fatalf("read-only external DB returned unexpected error: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Errorf("external DB permissions changed to %v, want 0444", info.Mode().Perm())
	}
}

// Writes wait for an external connection's lock, commit once released, and observe committed data
// (upstream test_write_replays_until_a_sibling_releases_the_lock).
func TestWriteLandsOnceASiblingReleasesItsLock(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-open', '1')`)
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	held, err := sibling.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g6j2-sibling', '1')`); err != nil {
		held.Rollback()
		t.Fatal(err)
	}
	saw := -1
	landed := make(chan error, 1)
	go func() {
		landed <- st.write(ctx, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_meta WHERE key = 'g6j2-sibling'`).Scan(&saw); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g6j2-after-sibling', '1')`)
			return err
		})
	}()
	// Wait until the background write occupies the writer connection and blocks on the sibling lock.
	for waiting := false; !waiting; {
		select {
		case err := <-landed:
			held.Rollback()
			t.Fatalf("write completed with %v while sibling still owned lock", err)
		default:
		}
		st.mu.Lock()
		writer := st.db
		st.mu.Unlock()
		_, waiting = occupantOf(writer)
		runtime.Gosched()
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-landed; err != nil {
		t.Fatalf("write failed after sibling released lock: %v", err)
	}
	if saw != 1 {
		t.Errorf("callback saw %d sibling rows, want 1", saw)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-sibling', 'g6j2-after-sibling')`); n != 2 {
		t.Errorf("row count = %d, want 2", n)
	}
}

// Write callbacks encountering SQLite busy errors roll back and replay cleanly, persisting only the successful attempt
// (upstream test_callback_raising_busy_is_rolled_back_and_replayed).
func TestCallbackMeetingABusyDatabaseIsRolledBackAndReplayed(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-open', '1')`)
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tries := 0
	err = st.write(ctx, func(tx *sql.Tx) error {
		tries++
		if _, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g6j2-replayed', ?)`, strconv.Itoa(tries)); err != nil {
			return err
		}
		if tries > 1 {
			return nil
		}
		// Active transaction owns the write lock, so concurrent writes on another connection fail with busy.
		_, err := other.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g6j2-other', '1')`)
		if !locked(err) {
			return errors.Join(errors.New("concurrent write did not return busy"), err)
		}
		return err
	})
	if err != nil || tries != 2 {
		t.Fatalf("write after busy returned %v after %d tries, want nil after 2", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g6j2-replayed' AND value = '2'`); n != 1 {
		t.Errorf("replayed attempt row count = %d, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-replayed', 'g6j2-other')`); n != 1 {
		t.Errorf("unexpected persisted rows count = %d, want 1", n)
	}
}

// Operations after Close reopen the store and log one warning once, while LetGo reopens silently
// (upstream test_queue_after_close_applies_inline and test_closing_inside_the_block_leaves_the_exit_clean).
func TestUseAfterCloseOpensAgainAndSaysSo(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-before', '1')`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	out := logLines(t)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-after', '1')`)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-again', '1')`)
	if n := strings.Count(out.String(), `"use":"write"`); n != 1 {
		t.Fatalf("writes after Close logged reopen %d times, want 1: %s", n, out)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-before', 'g6j2-after', 'g6j2-again')`); n != 3 {
		t.Errorf("row count = %d, want 3", n)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g6j2-again'`); n != 1 {
		t.Errorf("read after Close counted %d rows, want 1", n)
	}
	if n := strings.Count(out.String(), `"use":"read"`); n != 1 {
		t.Errorf("read after Close logged reopen %d times, want 1: %s", n, out)
	}
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-restored', '1')`)
	if strings.Contains(out.String(), `"use":`) {
		t.Errorf("reopen after LetGo unexpectedly logged warning: %s", out)
	}
}
