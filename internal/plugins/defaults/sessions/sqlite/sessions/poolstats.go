package sessions

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Limits of the readers of one database file: the connections they keep open at once, how many of those searches may hold at once so long
// searches leave readers for every other read, how long an idle connection stays open, and how often the log tells how the readers did
const (
	readPool     = 8
	searchPool   = max(1, readPool/2)
	readIdle     = 30 * time.Second
	poolLogEvery = time.Minute
)

// budget is what the readers of one database file share in this process, whichever store opened the file: the search permits, and the
// counts of how the reads went. The counts add up while any store of the process has the file open, and start over once the last one let
// it go
type budget struct {
	path string
	// searches holds one token for each search that runs on the readers of the file
	searches chan struct{}
	// stores counts the stores of this process that have the file open
	stores int

	mu sync.Mutex
	// inUse counts the reads in progress, and peak the most there were at once
	inUse, peak int
	// reads counts the reads, waits the reads that found every reader busy and waited for one, and unserved those waits that ended without
	// a reader, when the read was called off
	reads, waits, unserved int64
	// waited is the time all the waits took, and longest the longest of them
	waited, longest time.Duration
	// logged is when the log last told how the readers did
	logged time.Time
	// busyLogged is when the log last said reads waited for a reader, and busySince counts the waits since that line
	busyLogged time.Time
	busySince  int64
}

// poolStats is how the readers of one database file did, as budget counts it
type poolStats struct {
	Reads, Waits, Unserved int64
	Waited, Longest        time.Duration
	InUse, Peak, Cap       int
}

// budgets has the budget of each database file a store of this process has open, by the path with its links followed, and the path with
// its links followed for each path a store opened, so a read does not resolve the path again. A path stays resolved as it was while its
// file has a budget, because the stores that opened it keep that file open even when a link at the path comes to lead elsewhere
var budgets = struct {
	sync.Mutex
	all      map[string]*budget
	resolved map[string]string
}{all: map[string]*budget{}, resolved: map[string]string{}}

// budgetKey returns the path with its links followed, from the cache when a store opened the path before. The caller holds budgets
func budgetKey(path string) string {
	key, ok := budgets.resolved[path]
	if !ok {
		key = fsx.Resolved(path)
		budgets.resolved[path] = key
	}
	return key
}

// budgetLocked returns the budget of the database file at path, made when the process has none for it yet. The caller holds budgets
func budgetLocked(path string) *budget {
	key := budgetKey(path)
	b, ok := budgets.all[key]
	if !ok {
		b = &budget{path: key, searches: make(chan struct{}, searchPool), logged: time.Now()}
		budgets.all[key] = b
	}
	return b
}

// budgetOf returns the budget of the database file at path
func budgetOf(path string) *budget {
	budgets.Lock()
	defer budgets.Unlock()
	return budgetLocked(path)
}

// enroll counts a store that opened the database file at path among the stores that share its budget
func enroll(path string) {
	budgets.Lock()
	defer budgets.Unlock()
	budgetLocked(path).stores++
}

// leave takes a store that let the database file at path go from those that share its budget. The budget goes with the last of them, and
// so does every path the process resolved to the file
func leave(path string) {
	budgets.Lock()
	defer budgets.Unlock()
	key := budgetKey(path)
	if b, ok := budgets.all[key]; ok {
		if b.stores--; b.stores > 0 {
			return
		}
		delete(budgets.all, key)
	}
	for written, resolved := range budgets.resolved {
		if resolved == key {
			delete(budgets.resolved, written)
		}
	}
}

// borrow counts a read that starts on the readers. It takes a reader for a moment first, so a read that finds every reader busy waits for
// one here and the wait is counted. The read returns the reader at once, and its statements take one again as they run. It returns the
// release that ends the read, which does nothing the second time
func (b *budget) borrow(ctx context.Context, reader *sql.DB) (func(), error) {
	pool := reader.Stats()
	full := pool.MaxOpenConnections > 0 && pool.InUse >= pool.MaxOpenConnections
	started := time.Now()
	conn, err := reader.Conn(ctx)
	if full {
		b.waitedFor(time.Since(started), err == nil)
	}
	if err != nil {
		return nil, err
	}
	if err := conn.Close(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.inUse++
	b.reads++
	b.peak = max(b.peak, b.inUse)
	b.mu.Unlock()
	b.maybeLog()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.inUse--
			b.mu.Unlock()
		})
	}, nil
}

// waitedFor counts a read that waited the time given for a reader, which ended without one when served is false, and says in the log, at
// most once each poolLogEvery for the file, that reads wait because every reader is busy
func (b *budget) waitedFor(wait time.Duration, served bool) {
	now := time.Now()
	b.mu.Lock()
	b.waits++
	b.waited += wait
	b.longest = max(b.longest, wait)
	if !served {
		b.unserved++
	}
	b.busySince++
	due := now.Sub(b.busyLogged) >= poolLogEvery
	since := b.busySince
	if due {
		b.busyLogged, b.busySince = now, 0
	}
	b.mu.Unlock()
	if due {
		log.Warn().Str("path", b.path).Int("readers", readPool).Int64("waits", since).Str("waited", strs.Rounded(wait)).
			Msg("Every reader of the session database was busy, so reads waited for one. Long reads or slow storage, such as a network file " +
				"system, hold the readers. The log says this at most once a minute for the file")
	}
}

// admit takes a search permit of the file, waiting while every permit is out, and returns its release, which does nothing the second
// time. A search holds one, so searches never hold more than half of the readers
func (b *budget) admit(ctx context.Context) (func(), error) {
	select {
	case b.searches <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-b.searches }) }, nil
}

// stats returns how the readers of the file did so far
func (b *budget) stats() poolStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return poolStats{Reads: b.reads, Waits: b.waits, Unserved: b.unserved, Waited: b.waited, Longest: b.longest, InUse: b.inUse, Peak: b.peak,
		Cap: readPool}
}

// maybeLog tells in the log how the readers of the file did, at most once each poolLogEvery and never before the first window passed, so
// the size of the pool can be judged from what it served
func (b *budget) maybeLog() {
	now := time.Now()
	b.mu.Lock()
	due := now.Sub(b.logged) >= poolLogEvery
	if due {
		b.logged = now
	}
	b.mu.Unlock()
	if !due {
		return
	}
	st := b.stats()
	log.Info().Str("path", b.path).Int64("reads", st.Reads).Int("peak_in_use", st.Peak).Int("cap", st.Cap).Int64("waits", st.Waits).
		Dur("wait_total", st.Waited).Dur("wait_max", st.Longest).Int64("waits_unserved", st.Unserved).Msg("Session database read pool")
}
