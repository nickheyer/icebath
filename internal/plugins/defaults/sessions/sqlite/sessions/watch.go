package sessions

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Retention window for inter-process change notifications and polling fallback interval.
const (
	changesKept  = 10 * time.Minute
	changesEvery = 2 * time.Second
)

// changed notifies active subscribers of modified session IDs, broadcasting nil (full refresh) if a subscriber channel overflows.
func (s *store) changed(ids ...string) {
	s.feedMu.Lock()
	defer s.feedMu.Unlock()
	for watcher := range s.watchers {
		select {
		case watcher <- ids:
			continue
		default:
		}
		for drained := false; !drained; {
			select {
			case <-watcher:
			default:
				drained = true
			}
		}
		select {
		case watcher <- nil:
		default:
		}
	}
}

func (s *store) Subscribe() (<-chan []string, func()) {
	changes := make(chan []string, 64)
	s.feedMu.Lock()
	s.watchers[changes] = struct{}{}
	var ctx context.Context
	var done chan struct{}
	if s.pollDone == nil {
		ctx, s.pollEnd = context.WithCancel(context.Background())
		done = make(chan struct{})
		s.pollDone, s.pollBased = done, make(chan struct{})
	}
	based := s.pollBased
	s.feedMu.Unlock()
	if done != nil {
		go s.poll(ctx, done, based)
	}
	// Wait until the poller has read where the change log stands, so every change committed after Subscribe returns is one it reports.
	<-based
	return changes, func() {
		s.feedMu.Lock()
		defer s.feedMu.Unlock()
		delete(s.watchers, changes)
		// Wake the background poller when the last watcher unsubscribes so it can exit.
		if len(s.watchers) == 0 {
			select {
			case s.feedGone <- struct{}{}:
			default:
			}
		}
	}
}

// poll reports the changes other processes commit while subscribers exist. It watches the database file, WAL, and rollback journal and
// reads the change log on every notification and settings change, and also every changesEvery while filesystem notifications cannot be
// trusted to report in-place writes, or after a read failed. based closes once the poller has first read where the change log stands, or
// failed to.
func (s *store) poll(ctx context.Context, done, based chan struct{}) {
	defer close(done)
	waiting := true
	defer func() {
		if waiting {
			close(based)
		}
	}()
	// NameWatch avoids opening descriptors on the database file itself because closing extra descriptors drops POSIX SQLite locks.
	watch := fsx.NewNameWatch()
	defer watch.Close()
	// A settings change can point the store to another database, so it wakes the poller to watch that one and follow the store to it.
	moved := make(chan struct{}, 1)
	defer s.config.Follow(func() {
		select {
		case moved <- struct{}{}:
		default:
		}
	})()
	// last is the newest change read, from the database `from` (Database), or -1 before the first read. unbased is set while the first
	// read has failed after Subscribe stopped waiting for it, so the read that takes its place reports everything as changed.
	last, from, unbased := int64(-1), "", false
	// A commit to a database in WAL mode raises its file notification as it writes its frames, before readers can see it, so a
	// notification owes a read begun once the poller is behind every writer committing then (sqlitex.Behind). retry is how long the
	// poller waits before it tries again while a writer is in the way.
	owed, retry := false, time.Duration(0)
	for {
		s.feedMu.Lock()
		if len(s.watchers) == 0 || ctx.Err() != nil {
			// Clear pollDone only if it belongs to this goroutine rather than a newer Subscribe call.
			if s.pollDone == done {
				s.pollEnd()
				s.pollEnd, s.pollDone, s.pollBased = nil, nil, nil
			}
			s.feedMu.Unlock()
			return
		}
		s.feedMu.Unlock()
		s.mu.Lock()
		open, mode := s.path, s.mode
		s.mu.Unlock()
		// Watch the database the store opens next as well as the open one, so a write to a newly configured database wakes the poller,
		// whose read follows the store to it.
		next, _ := s.file()
		var files []string
		for _, path := range slices.Compact([]string{open, next}) {
			if path != "" {
				files = append(files, path, path+"-wal", path+"-journal")
			}
		}
		watch.Set(files...)
		if owed {
			ok, err := s.behind(ctx)
			switch {
			case ok:
				owed, retry = false, 0
			case err != nil && ctx.Err() == nil:
				log.Debug().Err(err).Msg("Could not wait out a writer committing to the session database, so the change watch reads it " +
					"again until it can")
			}
			if owed {
				retry = sqlitex.BehindRetry(retry, changesEvery)
			}
		}
		ids, seq, at, missed, err := s.foreign(ctx, last, from)
		if err == nil {
			switch {
			case missed || last < 0 && unbased:
				s.changed()
			case len(ids) > 0:
				s.changed(ids...)
			}
			last, from, unbased = seq, at, false
		}
		if waiting {
			waiting, unbased = false, err != nil
			close(based)
		}
		// Keep periodic polling enabled unless filesystem watches reliably detect in-place WAL/journal overwrites.
		heard := len(files) > 0 && watch.Trusted() && (mode == sqliteconfig.Delete || fsx.NameWatchHearsWrites)
		var wait time.Duration
		if !heard || err != nil {
			wait = changesEvery
		}
		if owed && (wait == 0 || retry < wait) {
			wait = retry
		}
		var t *time.Timer
		var due <-chan time.Time
		if wait > 0 {
			t = time.NewTimer(wait)
			due = t.C
		}
		select {
		case <-watch.Changed():
			// A reader of a rollback-journal database waits for a committing writer on its own, so only a write-ahead log owes a read,
			// or a database not open yet, whose mode the next read learns.
			s.mu.Lock()
			owed = owed || s.mode == sqliteconfig.WAL || s.mode == ""
			s.mu.Unlock()
			retry = 0
		case <-due:
		case <-moved:
		case <-s.feedGone:
		case <-ctx.Done():
		}
		if t != nil {
			t.Stop()
		}
	}
}

// behind goes behind the writers committing to the session database (sqlitex.Behind) on the writer connection: readers of a database in
// WAL mode open read-only, and a read-only connection cannot take the write lock.
func (s *store) behind(ctx context.Context) (bool, error) {
	if err := memlock.Check("read"); err != nil {
		return false, err
	}
	s.gate.RLock()
	defer s.gate.RUnlock()
	db, err := s.openFor(ctx, "read")
	if err != nil {
		return false, err
	}
	return sqlitex.Behind(ctx, db)
}

// stopPoll cancels and waits for the background poller before Close returns.
func (s *store) stopPoll() {
	s.feedMu.Lock()
	end, done := s.pollEnd, s.pollDone
	s.pollEnd, s.pollDone, s.pollBased = nil, nil, nil
	s.feedMu.Unlock()
	if done != nil {
		end()
		<-done
	}
}

// foreign returns the unique session IDs that other processes changed after seq after in the database from (Database), the newest seq
// it read, the database it read, and whether it read too late to tell what changed: change records expired before it read them, or the
// database is not the one after was read from (it was replaced, reopened or switched), so any session may have changed. Passing
// after < 0 returns only the newest seq.
func (s *store) foreign(ctx context.Context, after int64, from string) ([]string, int64, string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, after, from, false, err
	}
	defer done()
	// The read handle keeps the database open, so the database it reads is the one Database names until done.
	at := s.Database()
	if after < 0 || at != from {
		var newest int64
		err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&newest)
		return nil, newest, at, after >= 0, err
	}
	var oldest sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MIN(seq) FROM changes`).Scan(&oldest); err != nil {
		return nil, after, from, false, err
	}
	if !oldest.Valid {
		// If the table is empty, check sqlite_sequence to detect whether newer changes were pruned.
		var issued int64
		if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'changes'), 0)`).Scan(&issued); err != nil {
			return nil, after, from, false, err
		}
		return nil, issued, at, issued > after, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT seq, writer, session_id FROM changes WHERE seq > ? ORDER BY seq`, after)
	if err != nil {
		return nil, after, from, false, err
	}
	defer rows.Close()
	self, newest := s.self(), after
	var ids []string
	for rows.Next() {
		var seq int64
		var by, id string
		if err := rows.Scan(&seq, &by, &id); err != nil {
			return nil, after, from, false, err
		}
		newest = seq
		if by != self && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, after, from, false, err
	}
	// Gaps above `after+1` mean older change records expired before being read.
	missed := oldest.Valid && oldest.Int64 > after+1 && after > 0
	return ids, newest, at, missed, nil
}
