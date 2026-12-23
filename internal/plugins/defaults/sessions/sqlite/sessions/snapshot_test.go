package sessions

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
	"modernc.org/sqlite/vfs"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// metaRows counts state_meta rows matching key via the provided querier.
func metaRows(t *testing.T, q querier, key string) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM state_meta WHERE key = ?`, key).Scan(&n); err != nil {
		t.Fatalf("counting state_meta rows for %s: %v", key, err)
	}
	return n
}

// modeOf returns the active SQLite journal mode for the store.
func modeOf(st *store) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.mode
}

// rollbackStore opens a store configured with rollback DELETE journal mode.
func rollbackStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	if err := st.config.Set(sqliteconfig.JournalMode, sqliteconfig.Delete); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.Delete {
		t.Fatalf("store journal mode = %q, want %q", mode, sqliteconfig.Delete)
	}
	return st
}

// flakyDisk wraps a directory VFS and fails every read while failing is set, simulating disk read errors.
type flakyDisk struct {
	root    string
	failing atomic.Bool
}

func (d *flakyDisk) Open(name string) (fs.File, error) {
	f, err := os.Open(filepath.Join(d.root, filepath.FromSlash(name)))
	if err != nil {
		return nil, err
	}
	return flakyFile{File: f, disk: d}, nil
}

// flakyFile represents an open file managed by flakyDisk.
type flakyFile struct {
	*os.File
	disk *flakyDisk
}

func (f flakyFile) Read(b []byte) (int, error) {
	if f.disk.failing.Load() {
		return 0, errors.New("simulated disk read failure")
	}
	return f.File.Read(b)
}

// flakyReads opens the database at path using flakyDisk on a single connection that has already performed one read. Subsequent
// statements re-read the file header and fail with SQLite disk I/O errors while failing is true.
func flakyReads(t *testing.T, path string) (*sql.DB, *flakyDisk) {
	t.Helper()
	disk := &flakyDisk{root: filepath.Dir(path)}
	name, files, err := vfs.New(disk)
	if err != nil {
		t.Fatal(err)
	}
	// Register cleanup before opening the database so the database closes before the underlying VFS.
	t.Cleanup(func() {
		if err := files.Close(); err != nil {
			t.Error(err)
		}
	})
	db := openDB(t, "file:"+filepath.Base(path)+"?vfs="+name)
	if _, err := countRows(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db, disk
}

// countRows counts rows in table t of a temporary database.
func countRows(ctx context.Context, q querier) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&n)
	return n, err
}

// Under WAL, every statement in a snapshot sees the database state at view start: reads separated by a concurrent write agree, the
// snapshot reports consistent=true, and a subsequent read sees the new write (upstream transcript_read_snapshot, pinned).
func TestSnapshotUnderAWriteAheadLogHoldsAcrossAWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	write := storeExec(t, st)
	write(`INSERT INTO state_meta (key, value) VALUES ('k13b-first', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("store journal mode = %q, want %q", mode, sqliteconfig.WAL)
	}
	held, err := st.snapshot(ctx, func(q querier) error {
		if n := metaRows(t, q, "k13b-first"); n != 1 {
			t.Errorf("snapshot row count = %d, want 1", n)
		}
		return nil
	})
	if err != nil || !held {
		t.Fatalf("snapshot without concurrent write returned consistent=%v, err=%v", held, err)
	}
	var before, after int
	held, err = st.snapshot(ctx, func(q querier) error {
		before = metaRows(t, q, "k13b-during")
		write(`INSERT INTO state_meta (key, value) VALUES ('k13b-during', '1')`)
		after = metaRows(t, q, "k13b-during")
		return nil
	})
	if err != nil || !held {
		t.Fatalf("snapshot with concurrent write returned consistent=%v, err=%v", held, err)
	}
	if before != 0 || after != 0 {
		t.Errorf("snapshot reads around write returned (%d, %d), want (0, 0)", before, after)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-during'`); n != 1 {
		t.Errorf("post-snapshot read count = %d, want 1", n)
	}
}

// Under WAL, if a snapshot read transaction ends early (e.g., via a transient disk error), consistent=false is reported when a write
// occurs afterward, signaling the caller to retry (upstream ReadCheck.consistent, false when the transaction ended early).
func TestSnapshotWhoseReadEndedEarlyDoesNotHold(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	write := storeExec(t, st)
	write(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	var before, after int
	held, err := st.snapshot(ctx, func(q querier) error {
		before = metaRows(t, q, "k13b-ended")
		if _, err := q.ExecContext(ctx, `ROLLBACK`); err != nil {
			return err
		}
		write(`INSERT INTO state_meta (key, value) VALUES ('k13b-ended', '1')`)
		after = metaRows(t, q, "k13b-ended")
		return nil
	})
	if err != nil || held {
		t.Fatalf("snapshot after ended read transaction returned consistent=%v, err=%v", held, err)
	}
	if before != 0 || after != 1 {
		t.Errorf("reads around write returned (%d, %d), want (0, 1)", before, after)
	}
}

// Under a rollback journal, a snapshot executes statement by statement and uses the file header change counter to detect concurrent
// writes: it stays consistent without writes, reports consistent=false when reads span a write, and treats unreadable headers as
// inconsistent (upstream transcript_read_snapshot, unpinned).
func TestSnapshotUnderARollbackJournalCountsTheChanges(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	write := storeExec(t, st)
	held, err := st.snapshot(ctx, func(q querier) error {
		if n := metaRows(t, q, "k13b-open"); n != 1 {
			t.Errorf("snapshot row count = %d, want 1", n)
		}
		return nil
	})
	if err != nil || !held {
		t.Fatalf("snapshot without concurrent write returned consistent=%v, err=%v", held, err)
	}
	var before, after int
	held, err = st.snapshot(ctx, func(q querier) error {
		before = metaRows(t, q, "k13b-during")
		write(`INSERT INTO state_meta (key, value) VALUES ('k13b-during', '1')`)
		after = metaRows(t, q, "k13b-during")
		return nil
	})
	if err != nil || held {
		t.Fatalf("snapshot with concurrent write returned consistent=%v, err=%v", held, err)
	}
	if before != 0 || after != 1 {
		t.Errorf("reads around write returned (%d, %d), want (0, 1)", before, after)
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held, err = countedView(filepath.Join(t.TempDir(), "absent.db"), db, func(q querier) error {
		metaRows(t, q, "k13b-open")
		return nil
	})
	done()
	if err != nil || held {
		t.Errorf("snapshot with unreadable header returned consistent=%v, err=%v", held, err)
	}
}

// Under a rollback journal, reader connections open in read-write mode to recover hot journals left by crashed processes, while still
// rejecting explicit writes and waiting for concurrent commits using connBusy (upstream test_delete_mode_read_waits_for_other_process_commit).
func TestReadersOfARollbackJournalRefuseChanges(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var busy int64
	var only int
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&only); err != nil {
		t.Fatal(err)
	}
	if busy != connBusy.Milliseconds() || only != 1 {
		t.Errorf("reader busy_timeout = %d ms, query_only = %v, want %d ms and true", busy, only == 1, connBusy.Milliseconds())
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13b-reader', '1')`); err == nil {
		t.Error("rollback-mode reader allowed a write")
	}
	if n := metaRows(t, db, "k13b-reader"); n != 0 {
		t.Errorf("rejected write left %d rows", n)
	}
}

// A read with a custom lock timeout aborts with contention behind another process lock once that timeout expires, well before connBusy,
// and restores connBusy on the reader afterward (upstream _read_ctx_with_timeout).
func TestReadWaitingWaitsOnlyItsOwnWait(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	var during int64
	if err := st.readWaiting(ctx, 100*time.Millisecond, func(q querier) error {
		return q.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&during)
	}); err != nil {
		t.Fatal(err)
	}
	if during != 100 {
		t.Errorf("reader busy_timeout during read = %d ms, want 100", during)
	}
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := held.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	ran := false
	started := time.Now()
	err = st.readWaiting(ctx, 100*time.Millisecond, func(q querier) error {
		ran = true
		var n int
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_meta`).Scan(&n)
	})
	waited := time.Since(started)
	if _, err := held.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, fault.ErrContention) || !ran {
		t.Fatalf("read behind exclusive lock returned %v, callback ran=%v", err, ran)
	}
	if waited >= connBusy {
		t.Errorf("100 ms timed read waited %s behind lock", waited)
	}
	reader := readerOf(st)
	conns := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		var busy int64
		if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy != connBusy.Milliseconds() {
			t.Errorf("post-read busy_timeout = %d ms, want %d", busy, connBusy.Milliseconds())
		}
	}
}

// readWithin shares its timeout budget between acquiring a free reader and waiting for another process lock. Behind an exclusive lock,
// it fails with contention at timeout; when all readers are busy, it fails with deadline exceeded without running the callback.
// Every reader restores connBusy afterward (upstream _ledger_read bounds lock timeout on the connection).
func TestReadWithinSharesOneBound(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	const bound = 300 * time.Millisecond
	var during int64
	if err := st.readWithin(ctx, bound, func(q querier) error {
		return q.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&during)
	}); err != nil {
		t.Fatal(err)
	}
	if during <= 0 || during > bound.Milliseconds() {
		t.Errorf("reader busy_timeout during read = %d ms, want remaining budget from %s", during, bound)
	}
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := held.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	ran := false
	started := time.Now()
	err = st.readWithin(ctx, bound, func(q querier) error {
		ran = true
		var n int
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_meta`).Scan(&n)
	})
	waited := time.Since(started)
	if _, err := held.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, fault.ErrContention) || !ran {
		t.Fatalf("read behind exclusive lock returned %v, callback ran=%v", err, ran)
	}
	if waited >= connBusy {
		t.Errorf("read within %s waited %s behind lock", bound, waited)
	}
	reader := readerOf(st)
	conns := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		var busy int64
		if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy != connBusy.Milliseconds() {
			t.Errorf("post-read busy_timeout = %d ms, want %d", busy, connBusy.Milliseconds())
		}
	}
	ran = false
	started = time.Now()
	err = st.readWithin(ctx, bound, func(querier) error {
		ran = true
		return nil
	})
	waited = time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) || ran {
		t.Fatalf("read with all readers busy returned %v, callback ran=%v", err, ran)
	}
	if waited < bound || waited >= connBusy {
		t.Errorf("read within %s waited %s for a reader", bound, waited)
	}
}

// readRetrying retries a read up to three times after SQLite disk I/O errors and succeeds once the disk recovers. A snapshot that meets a
// transient error retries cleanly, and transient disk errors do not latch corruption (upstream
// test_transient_ioerr_on_pooled_read_is_retried_on_the_same_connection and test_transient_ioerr_on_get_messages_is_retried).
func TestReadRetryingTriesADiskErrorAgain(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	flaky, disk := flakyReads(t, scratch(t, `CREATE TABLE t(a)`, `INSERT INTO t VALUES (1)`))
	for _, failures := range []int{1, readRetries} {
		calls := 0
		err := st.readRetrying(ctx, func(db *sql.DB) error {
			calls++
			disk.failing.Store(calls <= failures)
			if n := metaRows(t, db, "k13b-open"); n != 1 {
				t.Errorf("reader row count = %d, want 1", n)
			}
			_, err := countRows(ctx, flaky)
			return err
		})
		disk.failing.Store(false)
		if err != nil || calls != failures+1 {
			t.Errorf("read with %d disk errors returned %v after %d calls, want nil after %d", failures, err, calls, failures+1)
		}
	}
	calls := 0
	held, err := st.snapshot(ctx, func(q querier) error {
		calls++
		disk.failing.Store(calls == 1)
		metaRows(t, q, "k13b-open")
		_, err := countRows(ctx, flaky)
		return err
	})
	disk.failing.Store(false)
	if err != nil || !held || calls != 2 {
		t.Errorf("snapshot after 1 disk error returned consistent=%v, err=%v after %d calls, want true after 2", held, err, calls)
	}
	if _, ok := latched(st.path); ok {
		t.Error("transient disk error latched database corruption")
	}
}

// Exhausted disk I/O retries return as a store transient error wrapping SQLite's error without latching corruption, and context
// cancellation during the backoff stops further retries (upstream test_persistent_ioerr_propagates_after_the_budget).
func TestReadRetryingGivesUpOnALastingDiskError(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	flaky, disk := flakyReads(t, scratch(t, `CREATE TABLE t(a)`, `INSERT INTO t VALUES (1)`))
	calls := 0
	err := st.readRetrying(ctx, func(db *sql.DB) error {
		calls++
		disk.failing.Store(true)
		_, err := countRows(ctx, flaky)
		return err
	})
	disk.failing.Store(false)
	if calls != readRetries+1 {
		t.Errorf("persistent disk error attempted %d times, want %d", calls, readRetries+1)
	}
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Kind != fault.ErrTransient || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("persistent disk error returned %T (%v), want store transient error", err, err)
	}
	if c, ok := code(err); !ok || c&0xff != codeIOErr {
		t.Errorf("SQLite disk I/O error missing from chain of %v", err)
	}
	if _, ok := latched(st.path); ok {
		t.Error("persistent disk error latched database corruption")
	}
	ended, cancel := context.WithCancel(ctx)
	calls = 0
	err = st.readRetrying(ended, func(db *sql.DB) error {
		calls++
		cancel()
		disk.failing.Store(true)
		defer disk.failing.Store(false)
		_, err := countRows(ctx, flaky)
		return err
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Errorf("canceled read during backoff returned %v after %d calls, want context error after 1", err, calls)
	}
}

// Non-transient read errors return immediately through the store error wrapper. A missing table returns a permanent error wrapping
// SQLite's error and referencing the database, while reader corruption latches the file (upstream _read_retrying_ioerr).
func TestReadRetryingTranslatesOtherFailures(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	calls := 0
	err := st.readRetrying(ctx, func(db *sql.DB) error {
		calls++
		var n int
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM k13b_absent`).Scan(&n)
	})
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Kind != fault.ErrPermanent || calls != 1 {
		t.Fatalf("read of missing table returned %T (%v) after %d calls", err, err, calls)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok || !strings.Contains(err.Error(), st.path) {
		t.Errorf("error missing SQLite error or database path: %v", err)
	}
	if _, ok := latched(st.path); ok {
		t.Error("missing table error latched database corruption")
	}
	_, corrupt := sqliteCorrupt(t)
	t.Cleanup(func() { unlatch(st.path) })
	calls = 0
	err = st.readRetrying(ctx, func(db *sql.DB) error {
		calls++
		return corrupt
	})
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Kind != fault.ErrCorrupt || calls != 1 {
		t.Fatalf("read on corrupt database returned %T (%v) after %d calls", err, err, calls)
	}
	if _, ok := latched(st.path); !ok {
		t.Error("reader corruption did not latch database corruption")
	}
}
