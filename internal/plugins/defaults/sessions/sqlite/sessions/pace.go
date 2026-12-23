package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Pacing constants for long search-index rewrites: holder-check interval in foreground, per-chunk retries,
// and linear retry backoff factor.
const (
	holderScan    = 2 * time.Second
	chunkAttempts = 3
	chunkBackoff  = 250 * time.Millisecond
)

// housekeepingLock suffixes the lock file synchronizing automatic server maintenance and TryMaintenance passes.
const housekeepingLock = ".maintenance.lock"

// holderWatch polls periodically on a background goroutine to report whether another process or store holds the database file.
type holderWatch struct {
	held atomic.Bool
	stop context.CancelFunc
	done chan struct{}
}

// watchHolders performs an immediate holder scan and repeats every interval until close or ctx cancellation.
func (s *store) watchHolders(ctx context.Context, path string, every time.Duration) *holderWatch {
	scan := func() bool { return len(s.vacuumBlockers(path)) > 0 }
	ctx, stop := context.WithCancel(ctx)
	w := &holderWatch{stop: stop, done: make(chan struct{})}
	w.held.Store(scan())
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				w.held.Store(scan())
			}
		}
	}()
	return w
}

// busy reports whether the latest holder scan found another holder (always false for nil watch).
func (w *holderWatch) busy() bool {
	return w != nil && w.held.Load()
}

// close stops periodic scans and waits for any in-flight scan to exit.
func (w *holderWatch) close() {
	if w == nil {
		return
	}
	w.stop()
	<-w.done
}

// pacer executes search-index rewrite chunks across separate transactions, adjusting chunk size toward foregroundCost or
// backgroundCost and inserting rest pauses when other holders are present or running in the background.
type pacer struct {
	background bool
	watch      *holderWatch
	rows       int
}

// pacing initializes a pacer (always slow in background, dynamically watched in foreground); caller must call close.
func (s *store) pacing(ctx context.Context, background bool) (*pacer, error) {
	p := &pacer{background: background, rows: firstChunk}
	if background {
		return p, nil
	}
	path, err := s.openPath(ctx)
	if err != nil {
		return nil, err
	}
	p.watch = s.watchHolders(ctx, path, holderScan)
	return p, nil
}

// close stops the pacer's holder watch.
func (p *pacer) close() {
	p.watch.close()
}

// slow reports whether the next chunk should run at background pace.
func (p *pacer) slow() bool {
	return p.background || p.watch.busy()
}

// restart resets chunk size to its initial value when switching to work with a different per-row cost.
func (p *pacer) restart() {
	p.rows = firstChunk
}

// run invokes step with bounded chunk sizes until step reports done, adapting chunk sizes by measured duration and retrying
// transient failures up to chunkAttempts times. Non-retriable errors (context cancellation, ErrHalted, structural corruption) abort immediately.
func (p *pacer) run(ctx context.Context, step func(rows int) (bool, error), tell func(slow bool)) error {
	failures := 0
	for {
		started := time.Now()
		more, err := step(p.rows)
		if err != nil {
			failures++
			if failures >= chunkAttempts || !retriable(ctx, err) {
				return err
			}
			log.Warn().Err(err).Int("attempt", failures).Msg("Session search index rewrite chunk failed; retrying")
			if err := sleepFor(ctx, chunkBackoff*time.Duration(failures)); err != nil {
				return err
			}
			continue
		}
		failures = 0
		slow := p.slow()
		if tell != nil {
			tell(slow)
		}
		if !more {
			return nil
		}
		cost := time.Since(started)
		target := foregroundCost
		if slow {
			target = backgroundCost
		}
		scale := min(2, max(0.5, float64(target)/float64(max(cost, 100*time.Microsecond))))
		p.rows = min(mostChunk, max(leastChunk, int(float64(p.rows)*scale)))
		if slow {
			if err := sleepFor(ctx, max(leastRest, cost*restFactor)); err != nil {
				return err
			}
		}
	}
}

// retriable reports whether a failed chunk should be retried (excluding cancelled contexts, halted stores, and structural corruption).
func retriable(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, sessions.ErrHalted) && !structural(err)
}

// sleepFor waits duration d or returns ctx.Err() if cancelled first.
func sleepFor(ctx context.Context, length time.Duration) error {
	timer := time.NewTimer(length)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// vacuumBlockers lists external processes and other open in-process stores holding path, which a VACUUM/checkpoint would invalidate.
func (s *store) vacuumBlockers(path string) []holder {
	return append(foreignHolders(path), s.inProcessHolders(path)...)
}

// writerElsewhere checks whether external holders hold path after closing this store's connections (failed closes count as active).
func (s *store) writerElsewhere(ctx context.Context) bool {
	live := true
	path := s.currentPath()
	if err := s.exclusively(func() error {
		live = liveWriter(ctx, path)
		return nil
	}); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Session store could not close connections for pre-vacuum check")
		return true
	}
	return live
}

// logicalSize returns page_count * page_size via readers, reflecting logical size even when WAL checkpoints lag behind.
func (s *store) logicalSize(ctx context.Context) (int64, bool) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, false
	}
	defer done()
	var pages, size int64
	if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) != nil || db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&size) != nil {
		return 0, false
	}
	return pages * size, true
}

// SearchOptimizable reports whether OptimizeSearch has pending work (detached/missing/empty indexes, incomplete backfills, or leftover trash).
func (a admin) SearchOptimizable(ctx context.Context) (bool, error) {
	db, done, err := a.s.read(ctx)
	if err != nil {
		return false, err
	}
	work, err := a.s.searchWork(ctx, db)
	done()
	if err != nil {
		return false, err
	}
	if a.s.health() != nil {
		return false, nil
	}
	return work.reason() != "", nil
}

// OptimizeSearch rebuilds and backfills search indexes in the foreground, optionally vacuuming afterward when unblocked.
func (a admin) OptimizeSearch(ctx context.Context, vacuum bool, progress sessions.Progress) error {
	if progress == nil {
		progress = func(string, sessions.Tone) {}
	}
	return a.s.optimizeSearch(ctx, vacuum, progress)
}

// SearchDrift returns search-index objects with stored SQL differing from the declared schema using a read-only connection.
func (a admin) SearchDrift(ctx context.Context) ([]string, error) {
	path, err := a.file()
	if err != nil {
		return nil, nil
	}
	var drift []string
	if err := readFile(path, func(db *sql.DB) error {
		var err error
		drift, err = searchDrift(ctx, db)
		return err
	}); err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to read session database search index layout")
		return nil, nil
	}
	return drift, nil
}

// SearchNotice returns search-index drift, inline-text storage flag, and pending backfill or trash state.
func (a admin) SearchNotice(ctx context.Context) (sessions.SearchNotice, error) {
	path, err := a.file()
	if err != nil {
		return sessions.SearchNotice{}, err
	}
	var notice sessions.SearchNotice
	err = readFile(path, func(db *sql.DB) error {
		var err error
		if notice.Drift, err = searchDrift(ctx, db); err != nil {
			return err
		}
		if notice.Inline, err = inlineText(ctx, db); err != nil {
			return err
		}
		for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
			_, marked, err := meta(ctx, db, prefix+"_high_water")
			if err != nil {
				return err
			}
			notice.Interrupted = notice.Interrupted || marked
		}
		trash, err := trashed(ctx, db)
		notice.Interrupted = notice.Interrupted || trash
		return err
	})
	if err != nil {
		return sessions.SearchNotice{}, translate(path, err)
	}
	return notice, nil
}

// searchDrift returns sorted names of declared search-index objects with SQL differing from the schema.
func searchDrift(ctx context.Context, q querier) ([]string, error) {
	want, err := declare(ctx)
	if err != nil {
		return nil, err
	}
	have, err := sqlitex.Read(ctx, q)
	if err != nil {
		return nil, err
	}
	var drift []string
	for _, name := range slices.Sorted(maps.Keys(want.Objects)) {
		if !slices.ContainsFunc([]index{wordIndex, trigramIndex, bigramIndex}, func(i index) bool { return i.owns(name) }) {
			continue
		}
		w := want.Objects[name]
		if h, ok := have.Objects[name]; ok && (h.Type != w.Type || sqlitex.Normalize(h.SQL) != sqlitex.Normalize(w.SQL)) {
			drift = append(drift, h.Name)
		}
	}
	return drift, nil
}

// inlineText reports whether the word FTS table stores message text inline rather than referencing an external content table.
func inlineText(ctx context.Context, q querier) (bool, error) {
	var statement string
	err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ? AND sql LIKE 'CREATE VIRTUAL TABLE%'`,
		wordIndex.table).Scan(&statement)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	compact := strings.ToLower(strings.Join(strings.Fields(statement), ""))
	return !strings.Contains(compact, "content="), nil
}

// Vacuum merges search indexes, compacts free pages, and returns the count of merged indexes.
func (a admin) Vacuum(ctx context.Context) (int, error) {
	return a.s.vacuum(ctx)
}

// FreeRatio returns the fraction of free database pages recoverable by vacuum.
func (a admin) FreeRatio(ctx context.Context) (float64, bool) {
	return a.s.freelist(ctx)
}

// LogicalSize returns page_count * page_size on the reader pool.
func (a admin) LogicalSize(ctx context.Context) (int64, bool) {
	return a.s.logicalSize(ctx)
}

// VacuumBlockers returns external processes and other open in-process stores holding the database file.
func (a admin) VacuumBlockers() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		return []sessions.Holder{{Target: "session database file unknown: " + cited(err), Unsure: true}}
	}
	return asHolders(a.s.vacuumBlockers(path))
}

// TryMaintenance acquires the non-blocking exclusive maintenance lock for the store and returns its release function.
func (a admin) TryMaintenance(ctx context.Context) (func(), bool) {
	path, err := a.file()
	if err != nil {
		return func() {}, false
	}
	release, err := fsx.Lock(ctx, path+housekeepingLock, 0)
	if err != nil {
		return func() {}, false
	}
	return release, true
}
