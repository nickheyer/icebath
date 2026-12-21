package sqlitex

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"time"
)

// behindFirst is how long a caller waits before it calls Behind again after the first call that found a writer in the way.
const behindFirst = 5 * time.Millisecond

// behindWait bounds how long Behind waits for a connection from the pool, so a caller that watches a database is never held up by its
// own process's work for longer.
const behindWait = 50 * time.Millisecond

// errReadOnly reports a connection that cannot take the write lock: SQLite begins only a read transaction on it for BEGIN IMMEDIATE, and
// that waits on no writer.
var errReadOnly = errors.New("the database connection is read-only, so it cannot wait out a writer")

// Behind waits out the writers committing to the database that db opens. A reader that a file notification wakes can read before the
// commit that raised the notification is visible: in WAL mode a commit writes its frames to the -wal file, syncs them, and only then
// publishes them in the wal-index, all while it holds the write lock, which it releases last. Behind begins an immediate transaction
// with no busy timeout and rolls it back at once, so it holds the write lock for an instant and never waits on it. It reports true when
// it held the lock: every writer that held the lock when Behind was called has released it, so a read transaction begun after Behind
// returns, on any connection, sees every commit those writers made. It reports false with a nil error while another connection holds the
// write lock, or while every connection of db's pool stays in use for behindWait, and the caller calls it again later (BehindRetry). In
// a rollback-journal database a reader waits on its own for a writer that is committing, so a caller there has nothing to wait out; a
// call there reports false while a writer holds the reserved lock. Behind reports an error when it cannot take the lock at all, as on a
// read-only connection. ctx ends the wait for a connection; the statements never wait on a lock, so they always run to their end and give
// the connection back to the pool with its busy timeout restored and no transaction open.
func Behind(ctx context.Context, db *sql.DB) (bool, error) {
	waiting, cancel := context.WithTimeout(ctx, behindWait)
	conn, err := db.Conn(waiting)
	cancel()
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return false, nil
		}
		return false, err
	}
	defer conn.Close()
	return behind(context.WithoutCancel(ctx), conn)
}

// BehindRetry returns how long a caller waits before it calls Behind again after a call reported false, given the wait before that call
// (0 after a call made at once): behindFirst first, then twice the wait before, and never more than most, the caller's own polling
// interval.
func BehindRetry(previous, most time.Duration) time.Duration {
	if previous <= 0 {
		return min(behindFirst, most)
	}
	return min(2*previous, most)
}

// behind takes and drops the write lock on conn without waiting for it (Behind). A connection whose transaction or busy timeout could not
// be put back is discarded rather than returned to the pool.
func behind(ctx context.Context, conn *sql.Conn) (bool, error) {
	if err := writable(conn); err != nil {
		return false, err
	}
	var timeout int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return false, err
	}
	_, began := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	var ended error
	if began == nil {
		_, ended = conn.ExecContext(ctx, "ROLLBACK")
	}
	_, restored := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(timeout, 10))
	if ended != nil || restored != nil {
		conn.Raw(func(any) error { return driver.ErrBadConn })
		return false, errors.Join(ended, restored)
	}
	switch {
	case began == nil:
		return true, nil
	case busy(began):
		return false, nil
	}
	return false, began
}

// writable returns errReadOnly for a connection that opened the main database read-only, where BEGIN IMMEDIATE would begin a transaction
// that holds no write lock.
func writable(conn *sql.Conn) error {
	return conn.Raw(func(driverConn any) error {
		probe, ok := driverConn.(interface {
			IsReadOnly(schema string) (bool, error)
		})
		if !ok {
			return errors.New("the SQLite driver cannot tell whether the connection is read-only")
		}
		readOnly, err := probe.IsReadOnly("main")
		if err == nil && readOnly {
			err = errReadOnly
		}
		return err
	})
}
