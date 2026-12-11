package room

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// feedLook is how often the feed reads the database for writes by other icebath processes while filesystem notifications cannot be
// trusted to report them, or after a read failed.
const feedLook = 2 * time.Second

// dueQuery returns the earliest future moment when a lease lapses, a router claim expires, or an owed revoke is due again. Each of
// them changes what the rooms runtime and room watchers see without any write.
const dueQuery = `SELECT MIN(at) FROM (` +
	`SELECT MIN(expires_at) AS at FROM leases WHERE released_at IS NULL AND expires_at > ?1 ` +
	`UNION ALL SELECT MIN(expires_at) FROM router_claims WHERE expires_at > ?1 ` +
	`UNION ALL SELECT MIN(next_at) FROM owed WHERE held = 0 AND next_at > ?1 AND expires_at > ?1)`

// feed reports changes to the rooms database: writes this process commits, writes that other icebath processes sharing the
// database commit, and the moments a lease, router claim, or owed revoke falls due with no write at all.
type feed struct {
	// mu guards changed, which closes on the next change of any origin.
	mu      sync.Mutex
	changed chan struct{}
	// look guards conn, seen, and known. conn is the connection the feed reads with, and seen is its data_version after the latest
	// change already reported.
	look  sync.Mutex
	conn  *sql.Conn
	seen  int64
	known bool
	// ctx bounds the watcher and stop cancels it. nudge asks the watcher to read its next deadline again after this process wrote,
	// and done closes when the watcher exits.
	ctx   context.Context
	stop  context.CancelFunc
	nudge chan struct{}
	done  chan struct{}
}

// Changes returns a channel that closes after the next change to the rooms database: a write committed by this process or by another
// icebath process sharing the database, or a lease, router claim, or owed revoke falling due. It returns nil when the store is closed
// or its database cannot be opened.
func (s *Store) Changes() <-chan struct{} {
	if f := s.feedOf(); f != nil {
		return f.waiter()
	}
	return nil
}

// feedOf returns the change feed, starting its watcher on first use, or nil when the store is closed or cannot open.
func (s *Store) feedOf() *feed {
	s.mu.Lock()
	f := s.feed
	s.mu.Unlock()
	if f != nil {
		return f
	}
	db, err := s.open(context.Background())
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db != db {
		return nil
	}
	if s.feed == nil {
		ctx, stop := context.WithCancel(context.Background())
		s.feed = &feed{ctx: ctx, stop: stop, nudge: make(chan struct{}, 1), done: make(chan struct{})}
		go s.follow(s.feed, db)
	}
	return s.feed
}

// unfeed stops the change feed and wakes its waiters, so they read the store again and see it closed or reopened.
func (s *Store) unfeed() {
	s.mu.Lock()
	f := s.feed
	s.feed = nil
	s.mu.Unlock()
	if f == nil {
		return
	}
	f.stop()
	<-f.done
	f.tell()
}

// touched reports a write this process committed to the change feed.
func (s *Store) touched() {
	s.mu.Lock()
	f := s.feed
	s.mu.Unlock()
	if f != nil {
		f.own()
	}
}

// waiter returns the channel that closes on the next change.
func (f *feed) waiter() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed == nil {
		f.changed = make(chan struct{})
	}
	return f.changed
}

// tell wakes every waiter.
func (f *feed) tell() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

// own records a write this process committed, so the watcher does not report its file notification as another process's write, and
// wakes the waiters. A commit by another process that lands in between is seen by those waiters when they read.
func (f *feed) own() {
	f.look.Lock()
	if f.conn != nil {
		if version, err := dataVersion(f.ctx, f.conn); err == nil {
			f.seen, f.known = version, true
		}
	}
	f.look.Unlock()
	f.tell()
	select {
	case f.nudge <- struct{}{}:
	default:
	}
}

// foreign reports whether a connection other than the feed's committed a change that own did not record. It also returns the next
// deadline and whether the database uses a write-ahead log.
func (f *feed) foreign() (moved bool, due time.Time, wal bool, err error) {
	f.look.Lock()
	defer f.look.Unlock()
	version, err := dataVersion(f.ctx, f.conn)
	if err != nil {
		return false, time.Time{}, false, err
	}
	moved = f.known && version != f.seen
	f.seen, f.known = version, true
	var at sql.NullInt64
	if err := f.conn.QueryRowContext(f.ctx, dueQuery, time.Now().UnixMilli()).Scan(&at); err != nil {
		return moved, time.Time{}, false, err
	}
	var mode string
	if err := f.conn.QueryRowContext(f.ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return moved, moment(at), false, err
	}
	return moved, moment(at), strings.EqualFold(mode, "wal"), nil
}

// dataVersion reads the SQLite data_version of conn, which changes whenever another connection commits to the database.
func dataVersion(ctx context.Context, conn *sql.Conn) (int64, error) {
	var version int64
	err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version)
	return version, err
}

// follow watches the database files until the feed stops. It reports writes by other processes when their file notifications arrive,
// and the next lease, router claim, or owed revoke deadline when it passes. It reads the database on a timer only while filesystem
// notifications cannot be trusted to report every write, or after a read failed.
func (s *Store) follow(f *feed, db *sql.DB) {
	defer close(f.done)
	conn, err := db.Conn(f.ctx)
	if err != nil {
		if f.ctx.Err() == nil {
			log.Warn().Err(err).Msg("Cannot watch the rooms database for changes by other icebath processes")
		}
		return
	}
	f.look.Lock()
	f.conn = conn
	f.look.Unlock()
	defer func() {
		f.look.Lock()
		f.conn = nil
		f.look.Unlock()
		conn.Close()
	}()
	path := s.path()
	// A name watch never opens the database files, because closing a second descriptor drops the POSIX locks SQLite holds on them.
	watch := fsx.NewNameWatch(path, path+"-wal", path+"-journal")
	defer watch.Close()
	for {
		moved, due, wal, err := f.foreign()
		switch {
		case err != nil && f.ctx.Err() != nil:
			return
		case err != nil:
			log.Debug().Err(err).Msg("Failed to read the rooms database for changes by other icebath processes")
		}
		if moved {
			f.tell()
		}
		if !f.wait(watch, err != nil || !watch.Trusted() || wal && !fsx.NameWatchHearsWrites, due) {
			return
		}
	}
}

// wait blocks until a file notification, a nudge, the next deadline, or the read timer when blind is set, and reports false once the
// feed stops. A passed deadline wakes the waiters itself, since no write announces it.
func (f *feed) wait(watch *fsx.Watch, blind bool, due time.Time) bool {
	var look, deadline <-chan time.Time
	if blind {
		timer := time.NewTimer(feedLook)
		defer timer.Stop()
		look = timer.C
	}
	if !due.IsZero() {
		timer := time.NewTimer(time.Until(due) + time.Millisecond)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-f.ctx.Done():
		return false
	case <-watch.Changed():
	case <-f.nudge:
	case <-look:
	case <-deadline:
		f.tell()
	}
	return true
}
