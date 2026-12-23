package sessions

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Retry bounds for read operations encountering a SQLite disk I/O error: retry count after the initial attempt and delay
// before each retry. A read-only connection cannot rebuild the WAL index, so a checkpoint or WAL reset in another process can
// cause a transient disk I/O error.
const (
	readRetries = 3
	readBackoff = 50 * time.Millisecond
)

// transientRead reports whether a read failed with the disk I/O error caused by another process modifying the WAL concurrently.
func transientRead(err error) bool {
	if c, ok := code(err); ok && c&0xff == codeIOErr {
		return true
	}
	return err != nil && strings.Contains(message(err), "disk i/o error")
}

// readRetrying executes fn on the store readers and retries up to readRetries times after readBackoff when SQLite or opening a
// reader returns a disk I/O error. Because fn only reads, retrying is safe. Database open errors are not retried because a disk I/O
// error there indicates an actual disk fault rather than a transient WAL state. Other errors and exhausted retries are returned via
// the store error wrapper, which latches structural corruption when encountered by a reader.
func (s *store) readRetrying(ctx context.Context, fn func(db *sql.DB) error) error {
	for attempt := 0; ; attempt++ {
		opened, err := s.readOnce(ctx, fn)
		if err == nil {
			return nil
		}
		if !opened || attempt >= readRetries || !transientRead(err) {
			return err
		}
		timer := time.NewTimer(readBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// readWaiting runs fn on a single reader with a temporary lock-wait timeout of busy, for reads that should not wait as long as
// connBusy (for example, turn reads before model calls). It restores connBusy after fn finishes regardless of outcome. Disk I/O errors
// trigger retries and all failures pass through the store error wrapper, matching readRetrying.
func (s *store) readWaiting(ctx context.Context, busy time.Duration, fn func(q querier) error) error {
	return s.readRetrying(ctx, func(db *sql.DB) error {
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		return lockWait(ctx, conn, busy, fn)
	})
}

// readWithin runs fn on a single reader within patience, used by ledger reads with a caller-facing deadline. Waiting for a free
// reader and waiting for another process lock share the same timeout budget, whereas readWaiting bounds only the lock wait. Timing out
// waiting for a reader returns the context deadline error without running fn; timing out on a lock returns contention. Disk I/O errors
// retry within the remaining budget, and all failures pass through the store error wrapper.
func (s *store) readWithin(ctx context.Context, patience time.Duration, fn func(q querier) error) error {
	until := time.Now().Add(patience)
	waiting, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	return s.readRetrying(waiting, func(db *sql.DB) error {
		conn, err := db.Conn(waiting)
		if err != nil {
			return err
		}
		defer conn.Close()
		return lockWait(ctx, conn, time.Until(until), fn)
	})
}

// lockWait runs fn on conn while its lock wait is temporarily bounded to busy, restoring connBusy when fn returns.
func lockWait(ctx context.Context, conn *sql.Conn, busy time.Duration, fn func(q querier) error) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(max(busy, 0).Milliseconds(), 10)); err != nil {
		return err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout = "+strconv.FormatInt(connBusy.Milliseconds(), 10))
	return fn(conn)
}

// readOnce executes fn once on the store readers and wraps any error through the store error handler. It reports whether the
// database was open when the failure occurred (meaning the error came from a reader or fn rather than opening the file).
func (s *store) readOnce(ctx context.Context, fn func(db *sql.DB) error) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		s.mu.Lock()
		opened := s.db != nil
		s.mu.Unlock()
		return opened, err
	}
	defer done()
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()
	return true, translate(path, fn(db))
}

// snapshot executes fn against a consistent view of the database so every statement on the querier observes the same state. Under WAL,
// fn runs inside a single read transaction on one reader, which does not block writes. Under a rollback journal, a long read transaction
// would block all writes, so fn executes statement by statement and checks the file header change counter to detect concurrent writes.
// snapshot reports whether the snapshot remained consistent: false under rollback mode if a write occurred between statements, or under
// WAL if the read transaction ended early and a subsequent write occurred. Transient disk I/O errors retry the snapshot operation.
func (s *store) snapshot(ctx context.Context, fn func(q querier) error) (bool, error) {
	held := false
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		s.mu.Lock()
		pinned, path := s.mode == sqliteconfig.WAL, s.path
		s.mu.Unlock()
		var err error
		if pinned {
			held, err = pinnedView(ctx, db, fn)
		} else {
			held, err = countedView(path, db, fn)
		}
		return err
	})
	return held, err
}

// pinnedView executes fn inside a single read transaction on one reader from db. SQLite preserves the connection data_version for
// the duration of an active read transaction, so a different data_version at the end indicates the transaction ended early and another
// write landed afterward.
func pinnedView(ctx context.Context, db *sql.DB, fn func(q querier) error) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The first schema read begins the read transaction, so the data_version read immediately after reflects that transaction.
	var tables, first, last int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&tables); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&first); err != nil {
		return false, err
	}
	if err := fn(tx); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&last); err != nil {
		return false, err
	}
	return first == last, nil
}

// countedView executes fn on db and compares the database file header change counter at path before and after. Under a rollback
// journal, every commit increments the counter, so matching values confirm no concurrent write landed. Unreadable headers are treated
// as inconsistent.
func countedView(path string, db *sql.DB, fn func(q querier) error) (bool, error) {
	before, known := changeCounter(path)
	if err := fn(db); err != nil {
		return false, err
	}
	after, still := changeCounter(path)
	return known && still && before == after, nil
}

// changeCounter reads the change counter from the database file header at path via cached probe file descriptors so reading does not
// release SQLite locks on the file.
func changeCounter(path string) (uint32, bool) {
	raw, ok := probes.Read(path, 0, sqlitex.HeaderSize)
	if !ok {
		return 0, false
	}
	header := sqlitex.ParseHeader(raw)
	return header.ChangeCounter, header.Valid
}
