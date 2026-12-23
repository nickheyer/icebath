package sessions

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Limits for the reader pool of a database file: maximum open reader connections, maximum concurrent searches so long
// searches leave readers available for other reads, idle connection lifetime, and stats logging interval.
const (
	readPool     = 8
	searchPool   = max(1, readPool/2)
	readIdle     = 30 * time.Second
	poolLogEvery = time.Minute
)

// budget tracks shared read permits and counters for a database file across all stores in this process.
// Counters accumulate while any store has the file open and reset after the last store closes it.
type budget struct {
	path string
	// searches caps concurrent search queries on the file's reader pool.
	searches chan struct{}
	// stores counts open stores in this process using the file.
	stores int

	mu sync.Mutex
	// inUse is the active read count; peak is the highest concurrent count observed.
	inUse, peak int
	// reads counts started reads; waits counts reads that blocked on a busy pool; unserved counts waits canceled before getting a reader.
	reads, waits, unserved int64
	// waited is the cumulative wait duration; longest is the maximum single wait.
	waited, longest time.Duration
	// logged records when pool stats were last logged.
	logged time.Time
	// busyLogged records when pool exhaustion was last logged; busySince counts waits since then.
	busyLogged time.Time
	busySince  int64
}

// poolStats summarizes read pool activity tracked by a budget.
type poolStats struct {
	Reads, Waits, Unserved int64
	Waited, Longest        time.Duration
	InUse, Peak, Cap       int
}

// budgets maps each resolved database file path to its shared budget and caches path symlink resolutions
// while the file remains open so reads do not re-resolve paths and symlink swaps do not split a live pool. Each map is made by its
// first entry.
var budgets struct {
	sync.Mutex
	all      map[string]*budget
	resolved map[string]string
}

// budgetKey returns the resolved path for path from the cache when already opened. Caller must hold budgets.
func budgetKey(path string) string {
	key, ok := budgets.resolved[path]
	if !ok {
		key = fsx.Resolved(path)
		if budgets.resolved == nil {
			budgets.resolved = map[string]string{}
		}
		budgets.resolved[path] = key
	}
	return key
}

// budgetLocked returns the budget for path, creating one if absent. Caller must hold budgets.
func budgetLocked(path string) *budget {
	key := budgetKey(path)
	b, ok := budgets.all[key]
	if !ok {
		b = &budget{path: key, searches: make(chan struct{}, searchPool), logged: time.Now()}
		if budgets.all == nil {
			budgets.all = map[string]*budget{}
		}
		budgets.all[key] = b
	}
	return b
}

// budgetOf returns the budget for the database file at path.
func budgetOf(path string) *budget {
	budgets.Lock()
	defer budgets.Unlock()
	return budgetLocked(path)
}

// enroll increments the open store reference count for the database file at path.
func enroll(path string) {
	budgets.Lock()
	defer budgets.Unlock()
	budgetLocked(path).stores++
}

// leave decrements the store reference count for path and deletes the budget and cached path resolutions when it reaches zero.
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

// borrow acquires and immediately releases a reader connection to record pool waits, tracks active read counts,
// and returns an idempotent release function.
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

// waitedFor records a wait duration, tracks unserved waits when served is false, and logs pool saturation at most once per poolLogEvery.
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
			Msg("Session database read pool saturated; reads waited for an available reader due to long queries or slow storage. " +
				"Logged at most once per minute per file")
	}
}

// admit acquires a search permit so searches use at most half the reader pool, returning an idempotent release function.
func (b *budget) admit(ctx context.Context) (func(), error) {
	select {
	case b.searches <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-b.searches }) }, nil
}

// stats returns a snapshot of the read pool counters for the file.
func (b *budget) stats() poolStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return poolStats{Reads: b.reads, Waits: b.waits, Unserved: b.unserved, Waited: b.waited, Longest: b.longest, InUse: b.inUse, Peak: b.peak,
		Cap: readPool}
}

// maybeLog logs read pool statistics at most once per poolLogEvery after the initial window.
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
