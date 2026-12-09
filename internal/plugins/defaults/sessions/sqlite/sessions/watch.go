package sessions

import (
	"context"
	"database/sql"
	"slices"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long the database keeps changes for watchers in other processes, and how often those watchers look
const (
	changesKept  = 10 * time.Minute
	changesEvery = 2 * time.Second
)

// changed tells every watcher which sessions changed. No ids means every session may have changed. A watcher that fell behind gets that
// message instead of the ids it has not read, so it never loses a change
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
	start := !s.polling
	s.polling = true
	s.feedMu.Unlock()
	if start {
		go s.poll()
	}
	return changes, func() {
		s.feedMu.Lock()
		defer s.feedMu.Unlock()
		delete(s.watchers, changes)
		// The last watcher gone wakes the poll, which then ends
		if len(s.watchers) == 0 {
			select {
			case s.feedGone <- struct{}{}:
			default:
			}
		}
	}
}

// poll watches for the changes other processes write while anyone watches the store, and tells the watchers which sessions changed. It
// looks again when the database file, the log or the journal changes. While no trusted watch hears each write, it also looks every
// changesEvery
func (s *store) poll() {
	ctx := context.Background()
	// A name watch opens none of the files, since closing a second handle on the database drops the locks SQLite holds on it
	watch := fsx.NewNameWatch()
	defer watch.Close()
	last := int64(-1)
	for {
		s.feedMu.Lock()
		if len(s.watchers) == 0 {
			s.polling = false
			s.feedMu.Unlock()
			return
		}
		s.feedMu.Unlock()
		s.mu.Lock()
		path, mode := s.path, s.mode
		s.mu.Unlock()
		if path == "" {
			path, _ = s.file()
		}
		if path != "" {
			watch.Set(path, path+"-wal", path+"-journal")
		} else {
			watch.Set()
		}
		if ids, seq, missed, err := s.foreign(ctx, last); err == nil {
			switch {
			case missed:
				s.changed()
			case len(ids) > 0:
				s.changed(ids...)
			}
			last = seq
		}
		// A missed change leaves a window showing a session as it was until the next write, so the period stays until a trusted watch hears
		// every write. Each write makes and removes a delete journal, which every system hears. A log or journal kept in place is written
		// over, which a name watch misses on the systems with kqueue
		heard := path != "" && watch.Trusted() && (mode == sqliteconfig.Delete || fsx.NameWatchHearsWrites)
		var t *time.Timer
		var due <-chan time.Time
		if !heard {
			t = time.NewTimer(changesEvery)
			due = t.C
		}
		select {
		case <-watch.Changed():
		case <-due:
		case <-s.feedGone:
		}
		if t != nil {
			t.Stop()
		}
	}
}

// foreign returns the sessions that other processes changed after the change with the given sequence number, each session once. It also
// returns the last sequence number seen, and whether changes after the given sequence number were dropped before anyone read them. A
// start of -1 reads no changes and only finds the current newest sequence number
func (s *store) foreign(ctx context.Context, after int64) ([]string, int64, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, after, false, err
	}
	defer done()
	if after < 0 {
		var newest int64
		err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&newest)
		return nil, newest, false, err
	}
	var oldest sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MIN(seq) FROM changes`).Scan(&oldest); err != nil {
		return nil, after, false, err
	}
	if !oldest.Valid {
		// Every change was dropped: one numbered past the last read was missed
		var issued int64
		if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'changes'), 0)`).Scan(&issued); err != nil {
			return nil, after, false, err
		}
		return nil, issued, issued > after, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT seq, writer, session_id FROM changes WHERE seq > ? ORDER BY seq`, after)
	if err != nil {
		return nil, after, false, err
	}
	defer rows.Close()
	self, newest := s.self(), after
	var ids []string
	for rows.Next() {
		var seq int64
		var by, id string
		if err := rows.Scan(&seq, &by, &id); err != nil {
			return nil, after, false, err
		}
		newest = seq
		if by != self && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, after, false, err
	}
	// Changes after the one read last were dropped unread, as when this process slept past how long they are kept
	missed := oldest.Valid && oldest.Int64 > after+1 && after > 0
	return ids, newest, missed, nil
}
