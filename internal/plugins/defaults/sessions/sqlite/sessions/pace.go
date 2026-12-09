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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Pacing of the long rewrites of the search indexes: how often a rewrite in the foreground looks again for other processes holding the
// database file, how many times one chunk is tried before the rewrite gives up, and the wait after a failed try, which grows with each
// failure in a row
const (
	holderScan    = 2 * time.Second
	chunkAttempts = 3
	chunkBackoff  = 250 * time.Millisecond
)

// housekeepingLock ends the name of the lock file beside the database that lets one process at a time run the automatic maintenance:
// the cleanup of the running server and a pass that TryMaintenance admits
const housekeepingLock = ".maintenance.lock"

// holderWatch tells a rewrite in the foreground whether another holder of the database file is there, from a scan that runs again every
// interval on a goroutine of its own. The rewrite reads only the flag, so a quiet store pays nothing for each chunk, and a writer that opens
// the file in the middle of the rewrite moves it to the slow pace within one interval
type holderWatch struct {
	held atomic.Bool
	stop context.CancelFunc
	done chan struct{}
}

// watchHolders scans once for other processes and other stores of this process that hold the database at path, so a holder there already
// slows the first chunk, and then scans again every interval until close runs or ctx ends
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

// busy reports whether the last scan found another holder. No watch finds none
func (w *holderWatch) busy() bool {
	return w != nil && w.held.Load()
}

// close stops the scans and waits for the scan under way to end. Closing no watch does nothing
func (w *holderWatch) close() {
	if w == nil {
		return
	}
	w.stop()
	<-w.done
}

// pacer runs the chunks of a long rewrite of the search indexes, each chunk its own transaction. In the foreground the chunks run back to
// back while no other holder of the database file is there, each sized toward foregroundCost. In the background, and in the foreground
// while the watch finds another holder, each chunk aims for backgroundCost and a rest follows it, at least leastRest and restFactor times
// what the chunk took, so the writes of the other holders get through
type pacer struct {
	background bool
	watch      *holderWatch
	rows       int
}

// pacing returns the pacer of a rewrite, always slow in the background, and in the foreground slow only while the watch it starts finds
// another holder of the open database file. The caller closes it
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

// close stops the watch of the pacer
func (p *pacer) close() {
	p.watch.close()
}

// slow reports whether the next chunk goes at the slow pace
func (p *pacer) slow() bool {
	return p.background || p.watch.busy()
}

// restart sizes the next chunk as the first one, for work whose rows cost something else than the rows before it
func (p *pacer) restart() {
	p.rows = firstChunk
}

// run runs step, which works through one chunk of at most rows rows in its own transaction, until step reports that no work is left. After
// each chunk that step finished, tell hears whether the next one goes at the slow pace, and the chunk size moves toward the time the pace
// aims for, at most doubled or halved at a time, so one slow chunk can't swing it. A chunk that fails is tried again after chunkBackoff
// times the failures in a row, up to chunkAttempts tries, and its error then ends the run, so a run that keeps failing stops and a later
// run resumes where the last commit left it. A failure that no retry heals ends the run at once: the end of ctx, a store that stopped
// saving, and damage outside the search index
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
			log.Warn().Err(err).Int("attempt", failures).Msg("A chunk of the session search index rewrite failed, so it runs again")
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

// retriable reports whether another try of a failed chunk may succeed: not once ctx ended, the store stopped saving or the file shows damage
// outside the search index
func retriable(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, sessions.ErrHalted) && !structural(err)
}

// sleepFor waits for the length of time, and returns the error of ctx when it ends first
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

// vacuumBlockers returns every holder that makes a vacuum of the database at path unsafe now: the other processes that hold it, and the
// other live stores of this process that have it open. A vacuum and the checkpoint after it retire the generation of the log that such a
// holder still reads
func (s *store) vacuumBlockers(path string) []holder {
	return append(foreignHolders(path), s.inProcessHolders(path)...)
}

// writerElsewhere is the admission of a vacuum: it reports whether a connection other than the store's own may be writing the database.
// The store closes its own connections first, because the probe that asks for the file alone counts them too, and they open again at
// the next read or write. A store that could not close its connections counts as written to
func (s *store) writerElsewhere(ctx context.Context) bool {
	live := true
	if err := s.exclusively(func() error {
		live = liveWriter(ctx, s.path)
		return nil
	}); err != nil {
		log.Debug().Err(err).Str("path", s.path).Msg("The session store could not close its connections for the check before a vacuum")
		return true
	}
	return live
}

// logicalSize returns the page count times the page size, read on the store's readers, which is the size of the main file once the log
// is brought into it, and false when the pages can't be read. It is the size to report after a vacuum: under a write-ahead log the
// rewrite waits in the log until a checkpoint, which another connection's read can hold off, so the size of the file lags behind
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

// SearchOptimizable reports whether OptimizeSearch has work: indexes detached after damage, missing or empty beside stored messages, a
// backfill an earlier rebuild left unfinished, or the data tables of a replaced index still being cleared. A store that refuses writes
// has none it could do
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

// OptimizeSearch brings the search indexes to the current layout in the foreground and to the end, then vacuums the file when vacuum is
// set and no other holder of the file is there. Progress hears a line between the transactions, never inside one
func (a admin) OptimizeSearch(ctx context.Context, vacuum bool, progress sessions.Progress) error {
	if progress == nil {
		progress = func(string, sessions.Tone) {}
	}
	return a.s.optimizeSearch(ctx, vacuum, progress)
}

// SearchDrift returns the search index objects in the store file whose statement differs from the statement the store declares for them,
// read on a connection of its own that can't write, so the read never makes, changes or repairs the file. A file that can't be read has
// none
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
		log.Debug().Err(err).Str("path", path).Msg("The search index layout of the session database could not be read")
		return nil, nil
	}
	return drift, nil
}

// SearchNotice returns what the notice about the search index storage reads, from one connection that can't write: the objects whose
// layout differs, whether the word index keeps the message text inside itself, and whether a rebuild left a backfill unfinished or the
// data tables of a replaced index wait to be cleared. A file that can't be read fails with its store error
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

// searchDrift lists, in name order, the views, triggers and virtual tables of the search indexes in the file the querier reaches whose
// statement differs from the one the store declares for them. An object the file lacks is no drift: the open makes it, and the trigram
// and bigram indexes are there only while the settings ask for them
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

// inlineText reports whether the word index keeps the message text inside itself, as an index made without an external content table
// does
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

// Vacuum merges the search indexes, rewrites the file to give back its free pages and returns how many indexes it merged first. A file
// the store refuses writes to is never rewritten
func (a admin) Vacuum(ctx context.Context) (int, error) {
	return a.s.vacuum(ctx)
}

// FreeRatio returns the share of pages that a vacuum would give back, read on the store's readers, and false when it can't be read
func (a admin) FreeRatio(ctx context.Context) (float64, bool) {
	return a.s.freelist(ctx)
}

// LogicalSize returns the page count times the page size, read on the store's readers, and false when it can't be read
func (a admin) LogicalSize(ctx context.Context) (int64, bool) {
	return a.s.logicalSize(ctx)
}

// VacuumBlockers returns each other process, and each other store of this process, that makes a vacuum of the store file unsafe now. A
// file that is not known can't be scanned, so it gives one unsure holder that says why
func (a admin) VacuumBlockers() []sessions.Holder {
	path, err := a.file()
	if err != nil {
		return []sessions.Holder{{Target: "the session database file is not known: " + cited(err), Unsure: true}}
	}
	return asHolders(a.s.vacuumBlockers(path))
}

// TryMaintenance takes the lock of the automatic maintenance of the store file without waiting, the lock the cleanup of a running server
// takes too, and returns its release. False when another process or pass holds the lock, or when the lock can't be taken at all, and the
// caller then skips its pass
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
