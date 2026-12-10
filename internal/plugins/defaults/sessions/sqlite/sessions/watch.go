package sessions

import (
	"context"
	"database/sql"
	"slices"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
		s.pollDone = done
	}
	s.feedMu.Unlock()
	if done != nil {
		go s.poll(ctx, done)
	}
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

// poll monitors the database file, WAL, and rollback journal for external writes while subscribers exist,
// falling back to polling every changesEvery unless filesystem notifications are reliable for writes.
func (s *store) poll(ctx context.Context, done chan struct{}) {
	defer close(done)
	// NameWatch avoids opening descriptors on the database file itself because closing extra descriptors drops POSIX SQLite locks.
	watch := fsx.NewNameWatch()
	defer watch.Close()
	last := int64(-1)
	for {
		s.feedMu.Lock()
		if len(s.watchers) == 0 || ctx.Err() != nil {
			// Clear pollDone only if it belongs to this goroutine rather than a newer Subscribe call.
			if s.pollDone == done {
				s.pollEnd()
				s.pollEnd, s.pollDone = nil, nil
			}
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
		// Keep periodic polling enabled unless filesystem watches reliably detect in-place WAL/journal overwrites.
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
		case <-ctx.Done():
		}
		if t != nil {
			t.Stop()
		}
	}
}

// stopPoll cancels and waits for the background poller before Close returns.
func (s *store) stopPoll() {
	s.feedMu.Lock()
	end, done := s.pollEnd, s.pollDone
	s.pollEnd, s.pollDone = nil, nil
	s.feedMu.Unlock()
	if done != nil {
		end()
		<-done
	}
}

// foreign returns unique session IDs modified by other processes after seq, the highest observed seq, and whether
// intermediate changes were pruned before being read. Passing after < 0 returns only the current max seq.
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
		// If the table is empty, check sqlite_sequence to detect whether newer changes were pruned.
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
	// Gaps above `after+1` mean older change records expired before being read.
	missed := oldest.Valid && oldest.Int64 > after+1 && after > 0
	return ids, newest, missed, nil
}
