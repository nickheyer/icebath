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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// metaRows counts the state_meta rows of the key that the querier reads
func metaRows(t *testing.T, q querier, key string) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM state_meta WHERE key = ?`, key).Scan(&n); err != nil {
		t.Fatalf("counting the rows of %s: %v", key, err)
	}
	return n
}

// modeOf returns the journal mode the store opened its file in
func modeOf(st *store) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.mode
}

// rollbackStore opens a store whose file keeps a rollback journal, as Delete in Journal mode in the settings makes it
func rollbackStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	if err := st.config.Set(sqliteconfig.JournalMode, sqliteconfig.Delete); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.Delete {
		t.Fatalf("the store opened its file in journal mode %q, want %q", mode, sqliteconfig.Delete)
	}
	return st
}

// flakyDisk hands SQLite the files of a folder, and fails every read while failing is set, the way a disk that reports an error does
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

// flakyFile is a file of a flakyDisk
type flakyFile struct {
	*os.File
	disk *flakyDisk
}

func (f flakyFile) Read(b []byte) (int, error) {
	if f.disk.failing.Load() {
		return 0, errors.New("the disk failed the read")
	}
	return f.File.Read(b)
}

// flakyReads opens the database file at path through a flakyDisk, on one connection that read the file once already. Each later statement
// reads the file header again as it begins, so it fails with SQLite's disk I/O error while the disk fails
func flakyReads(t *testing.T, path string) (*sql.DB, *flakyDisk) {
	t.Helper()
	disk := &flakyDisk{root: filepath.Dir(path)}
	name, files, err := vfs.New(disk)
	if err != nil {
		t.Fatal(err)
	}
	// Registered before the database opens, so the database closes before the file system that serves it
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

// countRows counts the rows of the table t of a scratch database
func countRows(ctx context.Context, q querier) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&n)
	return n, err
}

// Under a write-ahead log every statement of a view sees the file as it was when the view began: two reads around a write that lands
// between them agree, the view holds, and a read after the view sees the write (upstream transcript_read_snapshot, pinned)
func TestSnapshotUnderAWriteAheadLogHoldsAcrossAWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	write := storeExec(t, st)
	write(`INSERT INTO state_meta (key, value) VALUES ('k13b-first', '1')`)
	if mode := modeOf(st); mode != sqliteconfig.WAL {
		t.Fatalf("the store opened its file in journal mode %q, want %q", mode, sqliteconfig.WAL)
	}
	held, err := st.snapshot(ctx, func(q querier) error {
		if n := metaRows(t, q, "k13b-first"); n != 1 {
			t.Errorf("the view counted %d rows, want 1", n)
		}
		return nil
	})
	if err != nil || !held {
		t.Fatalf("a view with no write beside it answered held %v, %v", held, err)
	}
	var before, after int
	held, err = st.snapshot(ctx, func(q querier) error {
		before = metaRows(t, q, "k13b-during")
		write(`INSERT INTO state_meta (key, value) VALUES ('k13b-during', '1')`)
		after = metaRows(t, q, "k13b-during")
		return nil
	})
	if err != nil || !held {
		t.Fatalf("a view that a write landed in answered held %v, %v", held, err)
	}
	if before != 0 || after != 0 {
		t.Errorf("the reads of one view counted %d and %d rows around a write, want 0 and 0", before, after)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'k13b-during'`); n != 1 {
		t.Errorf("a read after the view counted %d rows, want 1", n)
	}
}

// Under a write-ahead log a view whose read transaction ended before the view did, as a passing disk error ends it, does not hold once a
// write landed after that end, so the caller reads again (upstream ReadCheck.consistent, false when the transaction ended early)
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
		t.Fatalf("a view whose read ended before a write answered held %v, %v", held, err)
	}
	if before != 0 || after != 1 {
		t.Errorf("the reads around the write counted %d and %d rows, want 0 and 1", before, after)
	}
}

// Under a rollback journal a view runs statement by statement, and the change counter in the file header tells whether a write landed
// between its statements: a view with no write beside it holds, and two reads around a write disagree and the view does not hold. A
// header that can't be read tells nothing, so that view does not hold either (upstream transcript_read_snapshot, unpinned)
func TestSnapshotUnderARollbackJournalCountsTheChanges(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	write := storeExec(t, st)
	held, err := st.snapshot(ctx, func(q querier) error {
		if n := metaRows(t, q, "k13b-open"); n != 1 {
			t.Errorf("the view counted %d rows, want 1", n)
		}
		return nil
	})
	if err != nil || !held {
		t.Fatalf("a view with no write beside it answered held %v, %v", held, err)
	}
	var before, after int
	held, err = st.snapshot(ctx, func(q querier) error {
		before = metaRows(t, q, "k13b-during")
		write(`INSERT INTO state_meta (key, value) VALUES ('k13b-during', '1')`)
		after = metaRows(t, q, "k13b-during")
		return nil
	})
	if err != nil || held {
		t.Fatalf("a view that a write landed in answered held %v, %v", held, err)
	}
	if before != 0 || after != 1 {
		t.Errorf("the reads around the write counted %d and %d rows, want 0 and 1", before, after)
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
		t.Errorf("a view whose header can't be read answered held %v, %v", held, err)
	}
}

// Under a rollback journal the readers open for writing, so one of them can roll back a journal that a crashed process left. They refuse
// every change, and they wait for another process's commit as long as every statement outside a write does (upstream
// test_delete_mode_read_waits_for_other_process_commit)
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
		t.Errorf("a reader waits %d ms for a commit and refuses changes %v, want %d ms and true", busy, only == 1, connBusy.Milliseconds())
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('k13b-reader', '1')`); err == nil {
		t.Error("a reader of a rollback journal wrote a row")
	}
	if n := metaRows(t, db, "k13b-reader"); n != 0 {
		t.Errorf("the refused write left %d rows", n)
	}
}

// A read with a lock wait of its own gives up behind another process's lock once that wait is over, with contention and long before the
// wait every read has, and every reader waits as long as every read does once it is done (upstream _read_ctx_with_timeout)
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
		t.Errorf("the read waits %d ms for a lock, want 100", during)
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
		t.Fatalf("a read behind another connection's exclusive lock answered %v, its callback run %v", err, ran)
	}
	if waited >= connBusy {
		t.Errorf("a read with a wait of 100 ms waited %s behind the lock", waited)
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
			t.Errorf("a reader waits %d ms for a lock after a read with its own wait, want %d", busy, connBusy.Milliseconds())
		}
	}
}

// A read within a bound shares it between the wait for a free reader and that reader's wait for another process's lock. Behind a lock
// it runs and fails with contention once the bound is over, long before the wait every read has. With every reader held it never runs
// and fails with the end of the bound. Every reader waits as long as every read does once it is done (upstream _ledger_read, whose one
// bound is the lock wait of its connection)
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
		t.Errorf("the read waits %d ms for a lock, want what is left of %s", during, bound)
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
		t.Fatalf("a read behind another connection's exclusive lock answered %v, its callback run %v", err, ran)
	}
	if waited >= connBusy {
		t.Errorf("a read within %s waited %s behind the lock", bound, waited)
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
			t.Errorf("a reader waits %d ms for a lock after a read within a bound, want %d", busy, connBusy.Milliseconds())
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
		t.Fatalf("a read with every reader held answered %v, its callback run %v", err, ran)
	}
	if waited < bound || waited >= connBusy {
		t.Errorf("a read within %s waited %s for a reader", bound, waited)
	}
}

// readRetrying runs a read again after SQLite's disk I/O error, three times at most, and a read that meets it fewer times answers once the
// disk reads again. A view that meets it runs again whole and holds. A passing disk error never latches the file as damaged (upstream
// test_transient_ioerr_on_pooled_read_is_retried_on_the_same_connection and test_transient_ioerr_on_get_messages_is_retried)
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
				t.Errorf("the store's readers counted %d rows, want 1", n)
			}
			_, err := countRows(ctx, flaky)
			return err
		})
		disk.failing.Store(false)
		if err != nil || calls != failures+1 {
			t.Errorf("a read that met %d disk errors answered %v after %d calls, want an answer after %d", failures, err, calls, failures+1)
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
		t.Errorf("a view that met one disk error answered held %v, %v after %d calls, want held after 2", held, err, calls)
	}
	if _, ok := latched(st.path); ok {
		t.Error("a passing disk error latched the database as damaged")
	}
}

// A disk I/O error that outlasts the retries returns as the store's transient error for it, with SQLite's error in its chain, and never
// latches the file as damaged. A context that ends during the pause before a retry stops the retries (upstream
// test_persistent_ioerr_propagates_after_the_budget)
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
		t.Errorf("a lasting disk error was read %d times, want %d", calls, readRetries+1)
	}
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Kind != fault.ErrTransient || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("a lasting disk error answered %T %v, not the store's transient error", err, err)
	}
	if c, ok := code(err); !ok || c&0xff != codeIOErr {
		t.Errorf("SQLite's disk I/O error is not in the chain of %v", err)
	}
	if _, ok := latched(st.path); ok {
		t.Error("a lasting disk error latched the database as damaged")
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
		t.Errorf("a read whose context ended during the pause answered %v after %d calls, want the context's error after 1", err, calls)
	}
}

// Every other failure of a read returns at once as the store's error for it. A table that is not there is a permanent failure that names
// the database with SQLite's error in its chain, and structural damage that a reader meets latches the file, because a reader is often
// the only one to meet it (upstream _read_retrying_ioerr, which notes every failure it gives back with note_storage_error)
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
		t.Fatalf("a read of a table that is not there answered %T %v after %d calls", err, err, calls)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok || !strings.Contains(err.Error(), st.path) {
		t.Errorf("the failure lacks SQLite's error or the database: %v", err)
	}
	if _, ok := latched(st.path); ok {
		t.Error("a missing table latched the database as damaged")
	}
	_, corrupt := sqliteCorrupt(t)
	t.Cleanup(func() { unlatch(st.path) })
	calls = 0
	err = st.readRetrying(ctx, func(db *sql.DB) error {
		calls++
		return corrupt
	})
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Kind != fault.ErrCorrupt || calls != 1 {
		t.Fatalf("a read that met structural damage answered %T %v after %d calls", err, err, calls)
	}
	if _, ok := latched(st.path); !ok {
		t.Error("structural damage that a reader met did not latch the database")
	}
}
