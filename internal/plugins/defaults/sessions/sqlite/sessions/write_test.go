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

// A store read while this goroutine holds a memory lock that other sessions wait on is refused with the sections held, and the same read
// after the unlock answers (upstream test_a_sqlite_read_under_the_session_stream_lock_is_caught)
func TestReadUnderAMemoryLockIsCaught(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-read', '1')`)
	stream := memlock.Reentrant("stream")
	stream.Lock()
	_, _, err := st.read(t.Context())
	stream.Unlock()
	if under, ok := errors.AsType[*memlock.UnderLock](err); !ok || under.Operation != "read" || len(under.Sections) == 0 {
		t.Fatalf("a read under the stream lock answered %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-read'`); n != 1 {
		t.Fatalf("the read after the unlock counted %d rows, want 1", n)
	}
}

// An activity stamp behind another connection that holds the write lock gives up with contention after about its half second of patience,
// because each try waits for the lock only what is left of the patience, and its callback never runs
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
		t.Fatalf("a stamp behind a held writer answered %v, its callback run %v", err, ran)
	}
	if waited >= 5*time.Second {
		t.Fatalf("a stamp with half a second of patience waited %s for the writer", waited)
	}
}

// A write that waits its whole patience for the writer connection of this process, which maintenance holds, is contention that says the
// holder is in this icebath, and its callback never runs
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
		t.Fatalf("a write behind the held writer connection answered %v, its callback run %v", err, ran)
	}
	if !strings.Contains(err.Error(), "this icebath") {
		t.Errorf("the refusal does not say the holder is in this icebath: %q", err.Error())
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13-after', '1')`)
}

// Maintenance gets no writer connection for a file the store refuses writes to, with the error a write gets, and gets it again once the
// file is mended (upstream _optimize_fts, which never issues an optimize on a quarantined or replaced handle)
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
		t.Fatalf("maintenance took the writer connection %p of a latched file", db)
	}
	if !errors.Is(err, fault.ErrQuarantined) || classify(err) != fault.CauseCorrupt {
		t.Fatalf("maintenance on a latched file was refused with %v", err)
	}
	st.mended(path)
	db, done, err = st.writing(ctx)
	if err != nil {
		t.Fatalf("maintenance on the mended file was refused with %v", err)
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
		t.Fatalf("maintenance on a replaced file was refused with %v", err)
	}
}

// The store guards the write-ahead log of the file it opens against a close elsewhere in this process, lets the guard go before its
// writer closes so the last close still ends the log, and guards the file again when a write opens it after a close (upstream
// test_holder_survives_stray_close_then_sibling_closes, test_reopened_writer_is_guarded_again and
// test_closing_writer_stays_guarded_until_sqlite_closes, at the store; the locks themselves are pinned in pkg/sqlitex)
func TestStoreGuardsTheLogItOpens(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-guard', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("the store runs the journal mode %q, want %q", mode, sqliteconfig.WAL)
	}
	guarded := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.guard.Held()
	}
	path := st.path
	if !sqlitex.Guarded() {
		if guarded() {
			t.Fatal("the store holds a guard on a system without the guard lock")
		}
		return
	}
	if !guarded() {
		t.Fatal("the store opened its file without a guard on the write-ahead log")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{path + "-wal", path + "-shm"} {
		if _, err := os.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the close left %s (%v): the guard still held the file when the writer closed", name, err)
		}
	}
	if guarded() {
		t.Fatal("the closed store kept its guard")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-reopened', '1')`)
	if !guarded() {
		t.Fatal("the store opened its file again without a guard on the write-ahead log")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g5f-guard', 'g5f-reopened')`); n != 2 {
		t.Fatalf("the reopened store reads %d of its rows, want 2", n)
	}
}

// A read runs while a write of this process holds the write lock and sees what was committed before it, and the readers refuse every
// change to the file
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
		t.Errorf("a read during the write saw %d uncommitted rows", during)
	}
	if after := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-pending'`); after != 1 {
		t.Errorf("a read after the commit saw %d rows, want 1", after)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13-reader', '1')`)
	done()
	if err == nil {
		t.Fatal("a reader wrote a row")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13-reader'`); n != 0 {
		t.Errorf("the refused write left %d rows", n)
	}
}

// A write that waits its whole patience for the writer connection while another write of this process holds the write lock is contention
// that says the holder is a write of this icebath, and its callback never runs. Once the holder commits, its record is gone and the next
// write goes through (upstream test_refused_within_patience_and_classified_as_in_process_contention and
// test_holder_record_is_cleared_after_release)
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
		t.Error("the write that holds the lock is not recorded as its holder")
	}
	if !errors.Is(err, fault.ErrContention) || !errors.Is(err, errWriterBusy) || ran {
		t.Fatalf("a write behind another write of this process answered %v, its callback run %v", err, ran)
	}
	if classify(err) != fault.CauseLocked || !strings.Contains(err.Error(), "another write of this icebath") {
		t.Errorf("the refusal does not say a write of this icebath holds the lock: %q", err.Error())
	}
	if waited >= 5*time.Second {
		t.Errorf("a write with 50 ms of patience waited %s for the writer connection", waited)
	}
	if _, held := ownerOf(st.path); held {
		t.Error("the holder record stays after its write committed")
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-after', '1')`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('k13b-holder', 'k13b-after')`); n != 2 {
		t.Errorf("the holder and the write after it left %d rows, want 2", n)
	}
}

// Each try of a write waits for another process's lock only what is left of its patience, a second at most, and once the write is over
// the writer connection waits as long as every statement outside a write does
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
		t.Errorf("a try of a write with %s of patience waits %d ms for the lock, want %d", writePatience, got, writerBusy.Milliseconds())
	}
	if got := busyIn(activityPatience); got <= 0 || got > activityPatience.Milliseconds() {
		t.Errorf("a try of a write with %s of patience waits %d ms for the lock", activityPatience, got)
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
		t.Errorf("the writer connection waits %d ms between writes, want %d", rest, connBusy.Milliseconds())
	}
}

// A write that meets another process's live summary lock on its session tries again after a short pause, so a write that lands while a
// summary is saved goes through once the summary is done (upstream test_a_write_refused_by_a_live_compression_lease_is_replayed)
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
		t.Fatalf("a write behind a summary lock answered %v after %d tries, want success after 3", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-replayed' AND value = '3'`); n != 1 {
		t.Errorf("the write that went through left %d rows, want 1", n)
	}
}

// A summary lock still held once the wait for it is over gives the refusal back after more than one try, and the wait never outlasts the
// write's own patience (upstream test_a_lease_still_held_after_the_compression_budget_raises)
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
		t.Fatalf("a write behind a summary lock that stays answered %v after %d tries", err, tries)
	}
	if waited >= compressionWait {
		t.Errorf("a write with a second of patience waited %s for a summary lock", waited)
	}
}

// SQLite's passing report that a step found no more rows, which a write on a log another writer appends to can meet, is tried again like a
// held lock until the write goes through, and any other error that SQLite did not raise returns at once as it is (upstream
// test_transient_interface_error_is_retried_to_success and test_unrelated_interface_error_propagates_immediately)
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
		t.Fatalf("a write that met no more rows three times answered %v after %d tries, want success after 4", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-rows' AND value = 'ok'`); n != 1 {
		t.Errorf("the write that went through left %d rows, want 1", n)
	}
	broken := errors.New("bad parameter or other API misuse")
	tries = 0
	err = st.write(ctx, func(tx *sql.Tx) error {
		tries++
		return broken
	})
	if err != broken || tries != 1 {
		t.Errorf("an unrelated error answered %v after %d tries, want it unchanged after 1", err, tries)
	}
}

// A database file in the settings folder that its owner may not write, as a backup restored by another tool or a run as another user
// leaves it, is made writable before the first connection opens it, and the store reads and writes it again (upstream
// test_sessiondb_selfheals_readonly_db_in_home)
func TestOpenMendsAReadOnlyFileInTheSettingsFolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-before', '1')`)
	path := st.path
	if !fsx.Within(fsx.Resolved(path), fsx.Resolved(st.config.Dir())) {
		t.Fatalf("the database %s is outside the settings folder %s", path, st.config.Dir())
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
		t.Errorf("the mended database holds %d of the two rows", n)
	}
	if err := access(path); err != nil {
		t.Errorf("the database file is still read-only after the open: %v", err)
	}
}

// A folder for the database inside the settings folder that its owner may not write is made writable before the first-open lock file is
// made in it, so the open takes that lock (upstream test_sessiondb_repairs_readonly_dir_before_fresh_db_lock)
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
	// The folder is removed after the test, which a folder its owner may not write stops
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-folder', '1')`)
	if st.path != path {
		t.Fatalf("the store opened %s, want %s", st.path, path)
	}
	if err := access(folder); err != nil {
		t.Errorf("the folder is still read-only after the open: %v", err)
	}
	if !fsx.IsFile(path + ".quarantine.lock") {
		t.Error("the first-open lock was not taken in the folder, so the folder was mended only after the lock was asked for")
	}
}

// A database file outside the settings folder that its owner may not write is refused with the command that fixes it, and its
// permissions stay as they are, since icebath mends only the files it owns (upstream test_sessiondb_actionable_error_outside_home)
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
	// The folder is removed after the test, which a read-only file stops on some systems
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	// This user writes every file whatever its permissions, as root does, so nothing is read-only to refuse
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
		t.Fatalf("a read-only database outside the settings folder answered %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Errorf("the refusal changed the permissions of the file outside the settings folder to %v", info.Mode().Perm())
	}
}

// A write behind another connection that holds the write lock waits for it and lands once that connection commits, and its callback sees
// what the other connection committed (upstream test_write_replays_until_a_sibling_releases_the_lock)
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
	// The write takes the writer connection of the store before it asks for the lock, so once it holds the connection it waits behind
	// the sibling
	for waiting := false; !waiting; {
		select {
		case err := <-landed:
			held.Rollback()
			t.Fatalf("the write behind the sibling's lock answered %v while the sibling still held it", err)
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
		t.Fatalf("the write behind the sibling's lock answered %v after the sibling let go", err)
	}
	if saw != 1 {
		t.Errorf("the write's callback saw %d rows of the sibling's commit, want 1", saw)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-sibling', 'g6j2-after-sibling')`); n != 2 {
		t.Errorf("the sibling and the write behind it left %d rows, want 2", n)
	}
}

// A callback that meets a busy database, as a statement that another connection's lock refuses, has its transaction rolled back and runs
// again, and only what the try that went through wrote stays (upstream test_callback_raising_busy_is_rolled_back_and_replayed)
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
		// The transaction of this try holds the write lock, so SQLite answers another connection's write busy at once
		_, err := other.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g6j2-other', '1')`)
		if !locked(err) {
			return errors.Join(errors.New("the other connection's write was not answered busy"), err)
		}
		return err
	})
	if err != nil || tries != 2 {
		t.Fatalf("a callback that met a busy database once answered %v after %d tries, want success after 2", err, tries)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g6j2-replayed' AND value = '2'`); n != 1 {
		t.Errorf("the try that went through left %d rows, want 1", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-replayed', 'g6j2-other')`); n != 1 {
		t.Errorf("the rolled back try or the refused write left rows: %d keys, want 1", n)
	}
}

// A write after Close opens the file again and says once in the log that it came after the close, and the next write says nothing more.
// A second Close is clean, a read after a Close says it too, and the open after LetGo, which a restore asks for, is silent (upstream
// test_queue_after_close_applies_inline and test_closing_inside_the_block_leaves_the_exit_clean)
func TestUseAfterCloseOpensAgainAndSaysSo(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-before', '1')`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("a second close answered %v", err)
	}
	out := logLines(t)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-after', '1')`)
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-again', '1')`)
	if n := strings.Count(out.String(), `"use":"write"`); n != 1 {
		t.Fatalf("the writes after the close logged the open again %d times, want once: %s", n, out)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-before', 'g6j2-after', 'g6j2-again')`); n != 3 {
		t.Errorf("the store reads %d of the rows written before and after the close, want 3", n)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'g6j2-again'`); n != 1 {
		t.Errorf("the read after the close counted %d rows, want 1", n)
	}
	if n := strings.Count(out.String(), `"use":"read"`); n != 1 {
		t.Errorf("the read after the close logged the open again %d times, want once: %s", n, out)
	}
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-restored', '1')`)
	if strings.Contains(out.String(), `"use":`) {
		t.Errorf("the open after LetGo logged an open after a close: %s", out)
	}
}
