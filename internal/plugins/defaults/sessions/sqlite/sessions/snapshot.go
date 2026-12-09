package sessions

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Bounds of the retry of a read that SQLite answers with a disk I/O error: the tries after the first, and the pause before each. A
// read-only connection can't rebuild the index of the write-ahead log, so a checkpoint or a reset of the log in another process shows it
// that error for a moment that passes on its own
const (
	readRetries = 3
	readBackoff = 50 * time.Millisecond
)

// transientRead reports whether a read failed with the disk I/O error that a read-only connection meets while another process changes
// the write-ahead log under it
func transientRead(err error) bool {
	if c, ok := code(err); ok && c&0xff == codeIOErr {
		return true
	}
	return err != nil && strings.Contains(message(err), "disk i/o error")
}

// readRetrying runs fn on the store's readers, and again up to readRetries times, each after readBackoff, while SQLite answers it, or the
// open of a reader for it, with a disk I/O error. fn only reads, so running it again changes nothing. The open of the database itself
// is not tried again, because a disk I/O error there is a real fault of the disk and not the passing state of the log. Any other
// failure, and a disk I/O error that outlasts the retries, returns as the store's error for it, which latches structural damage for the
// file, because a reader is often the only one to meet it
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

// readWaiting runs fn on one reader that waits at most busy for another process's lock, for a read that must not wait as long as connBusy,
// such as one a turn makes on its way to the model. The reader waits connBusy again once fn is done, whatever became of fn. A disk I/O
// error runs fn again, and every failure returns as the store's error for it, as readRetrying does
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

// readWithin runs fn on one reader within patience, for the read of a ledger whose caller waits for the answer: the wait for a free
// reader and that reader's wait for another process's lock share the one bound, where readWaiting bounds the lock wait alone. A wait for
// a reader that outlasts the bound fails with the deadline error of the context and fn never runs, and a lock that outlasts it fails
// with contention. A disk I/O error runs fn again within what is left of the bound, and every failure returns as the store's error for
// it, as readRetrying does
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

// lockWait runs fn on the reader conn while it waits at most busy for another process's lock, and has it wait connBusy again once fn is
// done, whatever became of fn
func lockWait(ctx context.Context, conn *sql.Conn, busy time.Duration, fn func(q querier) error) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(max(busy, 0).Milliseconds(), 10)); err != nil {
		return err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout = "+strconv.FormatInt(connBusy.Milliseconds(), 10))
	return fn(conn)
}

// readOnce runs fn once on the store's readers and returns its failure as the store's error for it. It reports whether the database was
// open when the read failed, so the failure came from a reader or from fn and not from the open of the file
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

// snapshot runs fn over one view of the database, so every statement it runs through the querier sees the file as it was at one moment.
// Under a write-ahead log fn runs inside one read transaction on one reader, which no write waits for. Under a rollback journal a read
// transaction held that long would keep every write waiting, so fn runs on the readers statement by statement, and the change counter in
// the file header tells whether a write landed meanwhile. snapshot reports whether the view held: false under a rollback journal when a
// write landed between the statements, and under a write-ahead log when the read transaction ended before fn did and a write landed after
// that end. The caller then reads again. A disk I/O error runs the whole view again, as readRetrying does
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

// pinnedView runs fn inside one read transaction on one reader of db. The data version SQLite keeps for the connection stays the same
// while its read transaction lasts, so a different version at the end shows that the transaction ended early and a write landed after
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
	// The first read of the schema starts the read transaction, so the version read next is the one it sees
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

// countedView runs fn on db and compares the change counter in the header of the file at path before and after. A commit under a rollback
// journal moves the counter, so an equal counter shows no write landed while fn read. A header that can't be read tells nothing, and the
// view is then taken as not held
func countedView(path string, db *sql.DB, fn func(q querier) error) (bool, error) {
	before, known := changeCounter(path)
	if err := fn(db); err != nil {
		return false, err
	}
	after, still := changeCounter(path)
	return known && still && before == after, nil
}

// changeCounter reads the change counter from the header of the database file at path, through the descriptors probes keeps, so the read
// never drops the locks SQLite holds on the file
func changeCounter(path string) (uint32, bool) {
	raw, ok := probes.Read(path, 0, sqlitex.HeaderSize)
	if !ok {
		return 0, false
	}
	header := sqlitex.ParseHeader(raw)
	return header.ChangeCounter, header.Valid
}
