package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Prefixes of the state_meta markers of a backfill of the word, the trigram and the bigram index: the highest id it indexes itself and how
// far it got
const (
	wordBackfill    = "fts_rebuild"
	trigramBackfill = "fts_trigram_rebuild"
	bigramBackfill  = "fts_cjk_rebuild"
)

// state_meta keys of a search index rebuild: the mark that the indexes are detached after damage, and the record of a rebuild of detached
// indexes that waits for other processes to let go of the database file
const (
	staleKey    = "fts_stale"
	deferralKey = "fts_rebuild_deferral"
)

// Pacing of a backfill: rows of the first chunk and their bounds, the time a chunk aims for in the foreground and the background, and how
// much longer than its chunk a background backfill rests
const (
	firstChunk     = 500
	leastChunk     = 50
	mostChunk      = 100_000
	foregroundCost = 250 * time.Millisecond
	backgroundCost = 50 * time.Millisecond
	restFactor     = 4
	leastRest      = 200 * time.Millisecond
)

// rebuildLock ends the name for the lock file beside the database that lets one process at a time rebuild its search indexes whole
const rebuildLock = ".fts_rebuild.lock"

// How long a rebuild waits for the rebuild lock: an open or a rebuild someone asked for waits long enough for another process to finish a
// whole rebuild, and the background retry does not wait, so a live holder never stalls it
const (
	rebuildWait = 120 * time.Second
	retryWait   = 0
)

// Spacing of the background mending: how often it looks again, the wait after the first try at a rebuild, which doubles after each try
// that does not rebuild, and the longest wait
const (
	mendTick     = time.Minute
	retryFirst   = time.Minute
	retryLongest = time.Hour
)

// When a rebuild that other processes keep from the database escalates: after this many deferrals spanning this long it ends the idle
// orphaned servers among them and the log names them as an error. Once the same processes have kept it this many times over this long,
// waiting is futile, and the log says to stop them
const (
	escalateAttempts = 3
	escalateAfter    = time.Minute
	futileAttempts   = 10
	futileAfter      = 30 * time.Minute
)

// Bounds of one merge pass over the search indexes after writes: the pages each merge command writes at most, and the merge commands per
// index
const (
	mergePages    = 500
	mergeCommands = 4
)

// commandShown is the number of characters of a holder's command line that the log of a futile rebuild shows
const commandShown = 120

// Search index a backfill fills from its source view, with the statements that make its view and table and those of the triggers that keep
// it in step, each named after its table
type index struct {
	prefix, table, source, columns string
	body, triggers                 string
}

var (
	wordIndex    = index{wordBackfill, "messages_fts", "messages_fts_src", "content, tool_name, tool_calls", ftsBody, ftsTriggers}
	trigramIndex = index{trigramBackfill, "messages_fts_trigram", "messages_fts_trigram_src", "content, tool_name", trigramBody, trigramTriggers}
	bigramIndex  = index{bigramBackfill, "messages_fts_cjk", "messages_fts_cjk_src", "content, tool_name, tool_calls", bigramBody, bigramTriggers}
)

// Indexes for Chinese, Japanese and Korean text, kept while the settings ask for them
var eastAsian = []index{trigramIndex, bigramIndex}

// triggerNames returns the triggers that keep the index in step: its insert, delete and update triggers on messages, and for the trigram
// index, whose view reads the source of each session, trigramSourceTrigger on sessions
func (i index) triggerNames() []string {
	names := []string{i.table + "_insert", i.table + "_delete", i.table + "_update"}
	if i.prefix == trigramBackfill {
		names = append(names, trigramSourceTrigger)
	}
	return names
}

// Whether the object of the name is one of the index: its view, its table or a trigger of it
func (i index) owns(name string) bool {
	name = strings.ToLower(name)
	return name == i.source || name == i.table || slices.Contains(i.triggerNames(), name)
}

// Takes the index out whole: its triggers, its view and its table, whose data tables stay behind as trash that the store clears in chunks
// (trashIndex), so taking out a large index never holds the write lock for as long as a drop of its pages takes
func (i index) drop(ctx context.Context, q querier) error {
	for _, trigger := range i.triggerNames() {
		if _, err := q.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trigger); err != nil {
			return err
		}
	}
	if _, err := q.ExecContext(ctx, "DROP VIEW IF EXISTS "+i.source); err != nil {
		return err
	}
	return trashIndex(ctx, q, i.table)
}

// Progress of a backfill: the id it indexed up to as the marker reads, which is not held within the range, and the highest id it indexes,
// false when none runs. A highest id that is no number above zero means none runs, and a marker that is no number reads as zero
func progressOf(ctx context.Context, q querier, prefix string) (int64, int64, bool, error) {
	high, ok, err := meta(ctx, q, prefix+"_high_water")
	if err != nil || !ok {
		return 0, 0, false, err
	}
	total, err := strconv.ParseInt(strings.TrimSpace(high), 10, 64)
	if err != nil || total <= 0 {
		return 0, 0, false, nil
	}
	done, _, err := meta(ctx, q, prefix+"_progress")
	if err != nil {
		return 0, 0, false, err
	}
	indexed, _ := strconv.ParseInt(strings.TrimSpace(done), 10, 64)
	return indexed, total, true, nil
}

// reached returns the id a backfill indexed up to, held within the range it covers
func reached(indexed, total int64) int64 {
	return min(max(indexed, 0), total)
}

// Starts a backfill of the index over every message stored, which its triggers then leave to it. None when there are no messages
func seed(ctx context.Context, q querier, prefix string) error {
	var high int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages`).Scan(&high); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, prefix+"_high_water", prefix+"_progress"); err != nil || high <= 0 {
		return err
	}
	if err := setMeta(ctx, q, prefix+"_high_water", strconv.FormatInt(high, 10)); err != nil {
		return err
	}
	return setMeta(ctx, q, prefix+"_progress", "0")
}

// reseedLost starts the backfill of the index over in the caller's write when its highest id is recorded and the marker of how far it got
// is gone or is no whole number, as upstream's _reseed_missing_progress does. The backfill would read such a marker as zero and index again
// what the index may hold already, so the index is emptied first unless it holds nothing, and the new backfill covers every stored message,
// since the emptying also takes out what the triggers indexed past the old highest id. A highest id that is no whole number above zero
// names no backfill, and its markers go
func reseedLost(ctx context.Context, q querier, i index) error {
	high, marked, err := meta(ctx, q, i.prefix+"_high_water")
	if err != nil || !marked {
		return err
	}
	if total, err := strconv.ParseInt(strings.TrimSpace(high), 10, 64); err != nil || total <= 0 {
		_, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, i.prefix+"_high_water", i.prefix+"_progress")
		return err
	}
	done, kept, err := meta(ctx, q, i.prefix+"_progress")
	if err != nil {
		return err
	}
	if _, unread := strconv.ParseInt(strings.TrimSpace(done), 10, 64); kept && unread == nil || !queryable(ctx, q, i.table) {
		return nil
	}
	if queryable(ctx, q, i.table+"_docsize") {
		var indexed int
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+i.table+`_docsize)`).Scan(&indexed); err != nil {
			return err
		}
		if indexed > 0 {
			if _, err := q.ExecContext(ctx, `INSERT INTO `+i.table+`(`+i.table+`) VALUES ('delete-all')`); err != nil {
				return err
			}
		}
	}
	log.Warn().Str("index", i.table).Msg("The session search index backfill had lost the mark of how far it got, so it starts over from an " +
		"empty index")
	return seed(ctx, q, i.prefix)
}

// Whether the search indexes were detached after damage, as the file says, which another process may have changed
func (s *store) isStale(ctx context.Context, q querier) bool {
	_, stale, err := meta(ctx, q, staleKey)
	if err != nil {
		return s.stale.Load()
	}
	s.stale.Store(stale)
	return stale
}

// remake drops the search indexes together with any data tables left without their index table, makes them again empty with their
// triggers, starts the backfills that fill them from the stored messages, and clears the marks of detached indexes and of a deferred
// rebuild, all in the caller's transaction. The trigram and bigram indexes are made only while the settings ask for them
func remake(ctx context.Context, q querier, cjk bool) error {
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		if err := i.drop(ctx, q); err != nil {
			return err
		}
	}
	if _, err := dropOrphanShadows(ctx, q, wordIndex.table, trigramIndex.table, bigramIndex.table); err != nil {
		return err
	}
	if err := seed(ctx, q, wordBackfill); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, ftsSchema); err != nil {
		return err
	}
	for _, i := range eastAsian {
		if _, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, i.prefix+"_high_water", i.prefix+"_progress"); err != nil {
			return err
		}
		if !cjk {
			continue
		}
		if err := seed(ctx, q, i.prefix); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, i.body+i.triggers); err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, staleKey, deferralKey)
	return err
}

// Makes the search indexes again, empty, with their triggers, and starts backfills that fill them while writes go on
func (s *store) reindex(ctx context.Context) error {
	cjk := s.config.GetBool(sqliteconfig.CJKFTS)
	err := s.write(ctx, func(tx *sql.Tx) error {
		return remake(ctx, tx, cjk)
	})
	if err == nil {
		s.stale.Store(false)
		s.trigram.Store(cjk)
		s.bigram.Store(cjk)
	}
	return err
}

// reindexStale makes the search indexes again as reindex does, when the file still says they are detached after damage, which another
// process may have changed meanwhile. It reports whether the indexes are attached once it returns. A failed rebuild leaves them detached
// and writes going on
func (s *store) reindexStale(ctx context.Context) (bool, error) {
	if _, err := s.remakeStale(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// remakeStale makes the search indexes again as reindex does, when the file still says they are detached after damage, and returns how
// many indexes it made: none when the file says they are attached, which another process may have done meanwhile. A failed rebuild leaves
// them detached and writes going on, which the log tells
func (s *store) remakeStale(ctx context.Context) (int, error) {
	cjk := s.config.GetBool(sqliteconfig.CJKFTS)
	rebuilt := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, stale, err := meta(ctx, tx, staleKey)
		if rebuilt = err == nil && stale; !rebuilt {
			return err
		}
		return remake(ctx, tx, cjk)
	})
	if err != nil {
		log.Error().Err(err).Msg("The automatic rebuild of the detached session search index failed. Writes go on with the index detached, and " +
			"searches scan the messages")
		return 0, err
	}
	s.stale.Store(false)
	if !rebuilt {
		return 0, nil
	}
	s.trigram.Store(cjk)
	s.bigram.Store(cjk)
	log.Warn().Msg("Made the detached session search index again and restored its triggers. Until it fills from the stored messages, " +
		"searches scan the messages it has yet to reach")
	if cjk {
		return 1 + len(eastAsian), nil
	}
	return 1, nil
}

// Indexes the next chunk of a backfill's messages, finishing it once it reaches the highest. The chunk is the next rows stored messages,
// never the next rows ids, so the ids a deleted session left free neither shrink a chunk nor let the next one span a run of dense ids; the
// last chunk takes what is left. The marker the write reads first is the claim, so backfills in two processes never index one message
// twice. Whether it is done, the id it got to, the highest id, and how many stored messages the chunk covered
func (s *store) chunk(ctx context.Context, i index, rows int) (bool, int64, int64, int64, error) {
	var done bool
	var indexed, total, covered int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		covered = 0
		if err := reseedLost(ctx, tx, i); err != nil {
			return err
		}
		from, high, running, err := progressOf(ctx, tx, i.prefix)
		if err != nil || !running {
			done, indexed, total = true, from, high
			return err
		}
		from = reached(from, high)
		upper := high
		var nth int64
		switch err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?`, from, high,
			max(rows, 1)-1).Scan(&nth); {
		case err == nil:
			upper, covered = nth, int64(max(rows, 1))
		case errors.Is(err, sql.ErrNoRows):
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE id > ? AND id <= ?`, from, high).Scan(&covered); err != nil {
				return err
			}
		default:
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+i.table+`(rowid, `+i.columns+`) SELECT id, `+i.columns+` FROM `+i.source+` WHERE id > ? AND id <= ?`,
			from, upper); err != nil {
			return err
		}
		indexed, total = upper, high
		if upper >= high {
			done = true
			_, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, i.prefix+"_high_water", i.prefix+"_progress")
			return err
		}
		return setMeta(ctx, tx, i.prefix+"_progress", strconv.FormatInt(upper, 10))
	})
	return done, indexed, total, covered, err
}

// backfillRows counts the stored messages at or below the highest id of a backfill, and those at or below the id it got to. The count reads
// the covering index rather than walking the ids, which takes far fewer pages on a large store
func (s *store) backfillRows(ctx context.Context, indexed, total int64) (int64, int64, error) {
	var all, done int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(id <= ?), 0) FROM messages WHERE +id <= ?`, indexed, total).Scan(&all, &done)
	})
	return all, done, err
}

// Runs the backfills to their end, each chunk sized toward a target time and claiming its rows in its own write, so backfills in several
// processes share the work without indexing a message twice. In the background the chunks always go at the slow pace, so writes barely
// notice. In the foreground they go back to back while no other holder of the database file is there, and at the slow pace while a scan
// every holderScan finds one, so a writer that opens the file in the middle of the fill keeps writing. A chunk that fails is tried again a
// few times before the fill gives up (pacer). progress hears, after each chunk, how far a backfill got and whether the fill goes at the
// slow pace. How far is told in stored messages, counted once a backfill and moved on by the messages each chunk covered, never in ids,
// whose gaps after a prune would read as no progress and then as a leap
func (s *store) fill(ctx context.Context, paced bool, progress func(label string, indexed, total int64, slow bool)) error {
	p, err := s.pacing(ctx, paced)
	if err != nil {
		return err
	}
	defer p.close()
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		p.restart()
		var messages, covered int64
		counted := false
		err := p.run(ctx, func(rows int) (bool, error) {
			done, indexed, total, chunked, err := s.chunk(ctx, i, rows)
			if err != nil {
				return false, err
			}
			if progress != nil && total > 0 {
				if counted {
					covered += chunked
				} else if messages, covered, err = s.backfillRows(ctx, indexed, total); err != nil {
					return false, err
				}
				counted = true
			}
			return !done, nil
		}, func(slow bool) {
			if progress != nil && counted {
				progress(i.table, min(covered, messages), messages, slow)
			}
		})
		if err != nil {
			return err
		}
		switch i {
		case trigramIndex:
			s.trigram.Store(s.config.GetBool(sqliteconfig.CJKFTS))
		case bigramIndex:
			s.bigram.Store(s.config.GetBool(sqliteconfig.CJKFTS))
		}
	}
	return nil
}

// Whether the indexes still need work: detached after damage, or a backfill not finished
func (s *store) unmended(ctx context.Context, q querier) (bool, bool, error) {
	stale := s.isStale(ctx, q)
	for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
		if _, _, running, err := progressOf(ctx, q, prefix); err != nil || running {
			return stale, running, err
		}
	}
	return stale, false, nil
}

// retry is the state of the retries of a rebuild of detached indexes between tries: when the next try may run, the wait it takes after
// that try, and the processes that held the database file when the last try deferred for them, nil when it did not. The background
// mending keeps the time and wait of a failed backfill in its own retry
type retry struct {
	after     time.Time
	interval  time.Duration
	pids      []int
	fillAfter time.Time
	fillWait  time.Duration
}

// recoveryRetry is the backoff of the rebuild of detached indexes that the background mending and RetrySearchRecovery share, so the two
// never try more often than one of them would, with the lock that lets one of them try at a time
type recoveryRetry struct {
	mu    sync.Mutex
	retry retry
}

// Rebuilds detached indexes and finishes backfills in the background, looking again every minute while they need work. A rebuild that
// other processes hold up waits a minute after its first try and twice as long after each later one, up to an hour, but goes at once when
// the processes that held it up change
func (s *store) mend(ctx context.Context) {
	if !s.mending.CompareAndSwap(false, true) {
		return
	}
	defer s.mending.Store(false)
	var r retry
	for {
		finished, err := s.mendOnce(ctx, &r)
		if finished {
			return
		}
		if err != nil {
			log.Warn().Err(err).Msg("Rebuilding the session search index failed; searches scan the messages until it succeeds")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(mendTick):
		}
	}
}

// Whether the indexes still need work, as unmended says, read from one view of the database so the stale mark and the backfill markers
// agree. A view a write cut into is read again once
func (s *store) needs(ctx context.Context) (bool, bool, error) {
	var stale, running bool
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			stale, running, err = s.unmended(ctx, q)
			return err
		})
		if err != nil || held {
			return stale, running, err
		}
	}
	return stale, running, nil
}

// mendOnce takes one look at the indexes: it rebuilds detached ones when the backoff the store keeps allows, then runs the backfills to
// their end and clears the data tables that replaced indexes left behind, the wait after a failed backfill or clearing kept in r. It
// reports whether nothing is left to do
func (s *store) mendOnce(ctx context.Context, r *retry) (bool, error) {
	stale, running, err := s.needs(ctx)
	if err != nil {
		return false, err
	}
	trash, err := s.hasTrash(ctx)
	if err != nil || !stale && !running && !trash {
		return err == nil, err
	}
	// Rebuilding, filling and clearing read or rewrite much of the file, so they wait for the wall as On battery says of indexing, searches
	// scanning the messages meanwhile
	if power.Wait(ctx, s.config, power.Indexing, "The search index of the sessions") != nil {
		return false, nil
	}
	if stale {
		s.retrying.mu.Lock()
		attached, err := s.retryStale(ctx, &s.retrying.retry)
		s.retrying.mu.Unlock()
		if err != nil || !attached {
			return false, err
		}
	}
	if time.Now().Before(r.fillAfter) {
		return false, nil
	}
	err = s.fill(ctx, true, nil)
	if err == nil {
		err = s.tearDown(ctx, true, nil)
	}
	if err != nil {
		r.fillWait = min(max(r.fillWait*2, retryFirst), retryLongest)
		r.fillAfter = time.Now().Add(r.fillWait)
		return false, err
	}
	r.fillAfter, r.fillWait = time.Time{}, 0
	return true, nil
}

// retryStale tries to rebuild detached indexes from the background when the backoff allows. A halted file is never rebuilt, and its
// backoff starts over, so a file opened again later is tried at once. Before the wait after the last try is over, it tries only when the
// processes that held the database file at the last deferral have changed. It reports whether the indexes are attached
func (s *store) retryStale(ctx context.Context, r *retry) (bool, error) {
	s.mu.Lock()
	halted, path := s.halted != nil, s.path
	s.mu.Unlock()
	if halted {
		r.after, r.interval = time.Time{}, 0
		return false, nil
	}
	at := time.Now()
	if at.Before(r.after) {
		if r.pids == nil || slices.Equal(holderPIDs(foreignHolders(path)), r.pids) {
			return false, nil
		}
		r.interval = 0
	}
	interval := r.interval
	if interval <= 0 {
		interval = retryFirst
	}
	r.after = at.Add(interval)
	r.interval = min(max(interval, retryFirst)*2, retryLongest)
	attached, err := s.recoverStale(ctx, r)
	if attached {
		r.interval = 0
	}
	return attached, err
}

// recoverStale rebuilds the detached indexes when no other process holds the database file and this process gets the rebuild lock without
// waiting. While other processes hold the file it records the deferral, keeps their pids for the next look and leaves the rebuild for a
// later try. It reports whether the indexes are attached
func (s *store) recoverStale(ctx context.Context, r *retry) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	// The path of the file the read opened, which a move of the database to another file changes once the read is done
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()
	b := s.blockers(ctx, db, path)
	done()
	if b.found {
		var record deferral
		if err := s.write(ctx, func(tx *sql.Tx) error {
			var err error
			record, err = recordDeferral(ctx, tx, b, now())
			return err
		}); err != nil {
			return false, err
		}
		r.pids = nil
		if len(b.holders) > 0 {
			r.pids = record.Holders
			tellDeferral(record, b.holders)
			return false, nil
		}
	}
	release, held := admission(ctx, path, retryWait)
	if !held {
		log.Warn().Msg("The rebuild of the detached session search index waits, because another process holds the rebuild lock. Writes go on, " +
			"and searches scan the messages")
		return false, nil
	}
	defer release()
	return s.reindexStale(ctx)
}

// blockage is what the scan before a rebuild of detached indexes found: the pids of the other processes that held the database file at
// first, and the holders that are left once the idle orphans among them ended. found is false when no other process held the file at
// first, and then the rebuild records no deferral
type blockage struct {
	scanned []int
	holders []holder
	found   bool
}

// blockers scans for other processes that hold the database file at the path or its logs open. When the deferrals of the rebuild, as the
// record that q reads tells, have reached the escalation, it first ends the idle orphaned servers among them and scans again
func (s *store) blockers(ctx context.Context, q querier, path string) blockage {
	holders := foreignHolders(path)
	if len(holders) == 0 {
		return blockage{}
	}
	b := blockage{scanned: holderPIDs(holders), holders: holders, found: true}
	raw, _, err := meta(ctx, q, deferralKey)
	if err != nil {
		raw = ""
	}
	if next := weighDeferral(raw, b.scanned, b.scanned, now()); next.escalated() {
		if reaped := s.reapOrphans(path, holders, escalateAfter); len(reaped) > 0 {
			log.Error().Ints("processes", reaped).Int64("deferrals", next.Attempts).Msg("Ended idle icebath servers that an ended icebath left " +
				"running, which kept the session search index from its rebuild. Checking which processes hold the database again")
			b.holders = foreignHolders(path)
		}
	}
	return b
}

// deferral is the record of a rebuild of detached indexes that other processes keep waiting: when the first deferral was and the latest,
// how many there were, the pids of the processes that held the file at the latest, since when and for how many deferrals that same set
// held it, and whether waiting for them is futile. Times are seconds since 1970, and the fields go in the order of their sorted JSON keys
type deferral struct {
	Attempts        int64   `json:"attempts"`
	FirstSeen       float64 `json:"first_seen"`
	Futile          bool    `json:"futile"`
	Holders         []int   `json:"holder_pids"`
	HoldersAttempts int64   `json:"holders_attempts"`
	HoldersSince    float64 `json:"holders_since"`
	LastSeen        float64 `json:"last_seen"`
}

// escalated reports whether the deferrals have gone on long enough to end idle orphans and to name the holders as an error
func (d deferral) escalated() bool {
	return d.Attempts >= escalateAttempts && d.LastSeen-d.FirstSeen >= escalateAfter.Seconds()
}

// weighDeferral counts one more deferral at the time at onto the record in raw, the JSON that the last deferral stored. scanned are the
// pids that held the file at first and decide whether the same processes still hold it. held are the pids left holding it, which the
// record keeps and which decide whether waiting is futile. A record that does not read as an object starts over, and so do its counts and
// times when one of them is not a number. A first time in the future or before 1970 becomes the time at
func weighDeferral(raw string, scanned, held []int, at float64) deferral {
	var record *jsonx.Object
	if value, err := jsonx.DecodeLoose([]byte(raw)); err == nil {
		record, _ = value.(*jsonx.Object)
	}
	next := deferral{Attempts: 1, FirstSeen: at, Holders: slices.Clip(append([]int{}, held...)), HoldersAttempts: 1, HoldersSince: at, LastSeen: at}
	first, firstOK := recordFloat(record, "first_seen", at)
	attempts, attemptsOK := recordInt(record, "attempts")
	since, sinceOK := recordFloat(record, "holders_since", at)
	holding, holdingOK := recordInt(record, "holders_attempts")
	if firstOK && attemptsOK && sinceOK && holdingOK {
		next.FirstSeen, next.Attempts, next.HoldersSince, next.HoldersAttempts = first, attempts+1, since, holding+1
	}
	if !(next.FirstSeen >= 0 && next.FirstSeen <= at) {
		next.FirstSeen = at
	}
	if math.IsNaN(next.HoldersSince) || math.IsInf(next.HoldersSince, 0) {
		next.HoldersSince = at
	}
	listed := make([]any, len(scanned))
	for i, pid := range scanned {
		listed[i] = int64(pid)
	}
	if !jsonx.Equal(record.Value("holder_pids"), listed) {
		next.HoldersSince, next.HoldersAttempts = at, 1
	}
	next.Futile = len(next.Holders) > 0 && next.HoldersAttempts >= futileAttempts && at-next.HoldersSince >= futileAfter.Seconds()
	return next
}

// recordFloat reads the number under the key of the record as Python's float() reads it, the fallback when the record lacks the key, and
// false when the value is no number
func recordFloat(record *jsonx.Object, key string, fallback float64) (float64, bool) {
	value, ok := record.Get(key)
	if !ok {
		return fallback, true
	}
	f, err := jsonx.PyFloat(value)
	return f, err == nil
}

// recordInt reads the whole number under the key of the record as Python's int() reads it, zero when the record lacks the key, and false
// when the value is no whole number that fits 64 bits
func recordInt(record *jsonx.Object, key string) (int64, bool) {
	value, ok := record.Get(key)
	if !ok {
		return 0, true
	}
	n, err := jsonx.PyInt(value)
	if err != nil || !n.IsInt64() {
		return 0, false
	}
	return n.Int64(), true
}

// recordDeferral counts one more deferral of the rebuild at the time at in the record the querier reads and writes, and returns the record
// as stored. A record that cannot be read starts over
func recordDeferral(ctx context.Context, q querier, b blockage, at float64) (deferral, error) {
	raw, _, err := meta(ctx, q, deferralKey)
	if err != nil {
		raw = ""
	}
	next := weighDeferral(raw, b.scanned, holderPIDs(b.holders), at)
	data, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	return next, setMeta(ctx, q, deferralKey, string(data))
}

// tellDeferral logs a deferral that the holders caused: always a warning, and an error once waiting is futile, which names each holder
// with its command line, or once the deferrals escalated
func tellDeferral(record deferral, holders []holder) {
	switch {
	case record.Futile:
		named := make([]string, len(record.Holders))
		for i, pid := range record.Holders {
			line := []rune(commandLine(pid))
			named[i] = fmt.Sprintf("process %d: %s", pid, string(line[:min(len(line), commandShown)]))
		}
		log.Error().Int64("deferrals", record.HoldersAttempts).Str("for", strs.Rounded(time.Duration((record.LastSeen-record.HoldersSince)*1e9))).
			Strs("holders", named).Msgf("The same processes have kept the session search index from its rebuild for so long that waiting is "+
			"futile. Stop only those other processes. This icebath keeps running, and its own retry rebuilds the index within %s of them "+
			"letting go. The doctor report shows this too", strs.Rounded(retryFirst))
	case record.escalated():
		log.Error().Int64("deferrals", record.Attempts).Strs("holders", describeBlockers(holders)).Msg("The session search index is still kept " +
			"from its rebuild by other processes. Stop them, and this icebath rebuilds it on its next try, or quit every one of them and run " +
			"Rebuild search in /storage. The doctor report shows this too")
	}
	log.Warn().Int64("deferral", record.Attempts).Strs("holders", describeBlockers(holders)).Msg("Left the detached session search index for a " +
		"later rebuild, because other processes hold the database or its logs open. Writes go on, and searches scan the messages")
}

// describeBlockers words each holder for the log: its pid and the files it holds, or why the scan could not tell
func describeBlockers(holders []holder) []string {
	out := make([]string, len(holders))
	for i, h := range holders {
		switch {
		case h.unsure:
			out[i] = h.target
		default:
			out[i] = fmt.Sprintf("process %d has %s", h.pid, h.target)
		}
	}
	return out
}

// holderPIDs returns the distinct pids of the holders that name one, in order
func holderPIDs(holders []holder) []int {
	pids := []int{}
	for _, h := range holders {
		if h.pid > 0 && !slices.Contains(pids, h.pid) {
			pids = append(pids, h.pid)
		}
	}
	slices.Sort(pids)
	return pids
}

// admission takes the lock file beside the database at the path that lets one process at a time rebuild its search indexes whole,
// waiting up to wait for another process to let go of it, and returns the release. A lock whose recorded holder ended for certain is
// broken. It returns false when another process kept the lock, when this process holds it already, or when the lock could not be taken,
// which the log tells, and the caller then leaves the rebuild for later
func admission(ctx context.Context, path string, wait time.Duration) (func(), bool) {
	lock := path + rebuildLock
	release, held, holder, err := fsx.LockRecorded(ctx, lock, 0)
	if err == nil && !held && wait > 0 && (holder == nil || holder.PID != os.Getpid()) {
		release, held, holder, err = fsx.LockRecorded(ctx, lock, wait)
	}
	switch {
	case held:
		return release, true
	case err != nil && ctx.Err() != nil:
	case err != nil:
		log.Warn().Str("lock", lock).Err(err).Msg("The rebuild lock of the session search index could not be taken, so the rebuild waits for a " +
			"later try")
	case holder != nil && holder.PID == os.Getpid():
		log.Debug().Str("lock", lock).Msg("This process holds the rebuild lock of the session search index already, so this rebuild leaves the " +
			"work to it")
	case wait <= 0:
		log.Info().Str("lock", lock).Str("holder", holder.String()).Msg("Another process is rebuilding the session search index, so this try " +
			"waits for a later one")
	default:
		log.Warn().Str("lock", lock).Str("holder", holder.String()).Str("waited", strs.Rounded(wait)).Msg("Another process kept the rebuild " +
			"lock of the session search index past the wait, so this rebuild waits for a later try")
	}
	return func() {}, false
}

// detach drops the triggers of the damaged search indexes and marks them stale in one transaction on the writer connection, so writes go
// on and searches scan until a rebuild makes the indexes again. The caller holds the gate, a write or a search that met the damage. It
// waits out another writer for as long as a write does, and before each try it checks that the file is still the one opened and not found
// damaged, so nothing is written to a halted file. Indexes detached already give the cause back, and so does a detach that fails, which
// the log tells
func (s *store) detach(ctx context.Context, cause error) error {
	db, err := s.open(ctx)
	if err != nil {
		log.Error().Err(err).AnErr("damage", cause).Msg("The damaged session search index could not be detached, because the session " +
			"database could not be opened for the write")
		return cause
	}
	if s.isStale(ctx, db) {
		return cause
	}
	start := time.Now()
	for {
		if err := s.health(); err != nil {
			return err
		}
		err := s.once(ctx, db, func(tx *sql.Tx) error {
			for _, trigger := range indexTriggers {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+trigger); err != nil {
					return err
				}
			}
			return setMeta(ctx, tx, staleKey, cause.Error())
		})
		if err == nil {
			break
		}
		if elapsed := time.Since(start); locked(err) && elapsed < writePatience {
			if err := pause(ctx, elapsed, writePatience); err != nil {
				return err
			}
			continue
		}
		log.Error().Err(err).AnErr("damage", cause).Msg("The damaged session search index could not be detached, so the write that met the " +
			"damage fails")
		return cause
	}
	s.stale.Store(true)
	log.Error().Err(cause).Msg("The session search index is damaged. The messages are kept, and searches scan them until a background " +
		"rebuild remakes the index")
	s.remend()
	return nil
}

// mergeIndexes runs bounded merges over each search index table the file has, so the indexes never split into more segments than a search
// reads quickly. It first lowers each index's merge threshold to two segments, which the index keeps in its own settings, so a merge
// works on every level. Then it runs up to commands merges per index, each writing at most pages pages, and stops on an index once a merge
// changed nothing beyond itself. Each command commits alone, so other processes write between them. An index table that cannot be read
// is passed over. It returns the number of merge commands it ran. Both counts must be above zero
func mergeIndexes(ctx context.Context, db *sql.DB, pages, commands int) (int, error) {
	if pages <= 0 || commands <= 0 {
		return 0, fmt.Errorf("A search index merge takes a page count and a command count above zero, not %d and %d.", pages, commands)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	ran := 0
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		if !queryable(ctx, conn, i.table) {
			continue
		}
		var lowered int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+i.table+`_config WHERE k = 'usermerge' AND v = 2`).Scan(&lowered); err != nil ||
			lowered == 0 {
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+i.table+`(`+i.table+`, rank) VALUES ('usermerge', 2)`); err != nil {
				return ran, err
			}
		}
		for range commands {
			before, err := totalChanges(ctx, conn)
			if err != nil {
				return ran, err
			}
			if _, err := conn.ExecContext(ctx, `INSERT INTO `+i.table+`(`+i.table+`, rank) VALUES ('merge', ?)`, pages); err != nil {
				return ran, err
			}
			ran++
			after, err := totalChanges(ctx, conn)
			if err != nil {
				return ran, err
			}
			if after-before < 2 {
				break
			}
		}
	}
	return ran, nil
}

// queryable reports whether the table can be read
func queryable(ctx context.Context, q querier, table string) bool {
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM `+table+` LIMIT 0`)
	if err != nil {
		return false
	}
	return rows.Close() == nil
}

// totalChanges returns the number of rows the connection changed since it opened, the statements that a statement ran for it included
func totalChanges(ctx context.Context, q querier) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n)
	return n, err
}

// RebuildSearch rebuilds the search indexes from the stored messages, as the sessions.Searching contract says. Each index the file keeps
// attached is rebuilt in a commit of its own over the messages its triggers keep in step, so a backfill under way keeps its place and the
// messages it has yet to reach stay its own. Indexes set aside after damage, before the rebuild or by damage it meets, are made again
// whole, attached and filled, so they serve searches again once it returns
func (s *store) RebuildSearch(ctx context.Context) (int, error) {
	path, err := s.openPath(ctx)
	if err != nil {
		return 0, err
	}
	if err := s.health(); err != nil {
		return 0, err
	}
	if holders := foreignHolders(path); len(holders) > 0 {
		log.Warn().Strs("holders", describeBlockers(holders)).Msg("Left the session search index as it is, because other processes hold the " +
			"database or its logs open. Writes go on")
		return 0, nil
	}
	release, admitted := admission(ctx, path, rebuildWait)
	if !admitted {
		return 0, nil
	}
	defer release()
	// The file may have been replaced while the rebuild waited for the lock
	if err := s.health(); err != nil {
		return 0, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	stale := s.isStale(ctx, db)
	present, err := presentIndexes(ctx, db)
	done()
	if err != nil {
		return 0, err
	}
	if stale {
		if made, err := s.remakeWhole(ctx); err != nil || made > 0 {
			return made, err
		}
	}
	rebuilt := 0
	for _, i := range present {
		err := s.write(ctx, func(tx *sql.Tx) error {
			return i.rebuild(ctx, tx)
		})
		if err == nil {
			rebuilt++
			continue
		}
		if halted := s.health(); halted != nil {
			return rebuilt, halted
		}
		if structural(err) || indexScoped(err) || schemaMalformed(err) {
			log.Error().Str("index", i.table).Err(err).Msg("The session search index could not be rebuilt, because the database reports damage. " +
				"Check and mend it with Repair in /storage")
		} else {
			log.Warn().Str("index", i.table).Err(err).Msg("The session search index could not be rebuilt")
		}
	}
	// A rebuild that met damage in an index set the indexes aside, and they are made again whole
	if rebuilt < len(present) && s.stale.Load() {
		return s.remakeWhole(ctx)
	}
	return rebuilt, nil
}

// remakeWhole makes detached indexes again under the rebuild lock the caller holds and fills them from the stored messages, and returns
// how many indexes it made: none when the file says they are attached. A fill that fails is left to the background mending, which the log
// tells, because the indexes serve already with the scan of what they have yet to reach. The data tables the detached indexes left behind
// are cleared by the background mending too. A make that fails leaves the indexes detached and counts none, and a file found damaged on
// the way fails with the store's error for it
func (s *store) remakeWhole(ctx context.Context) (int, error) {
	made, err := s.remakeStale(ctx)
	if err != nil {
		if halted := s.health(); halted != nil {
			return 0, halted
		}
		return 0, nil
	}
	if made == 0 {
		return 0, nil
	}
	if err := s.fill(ctx, false, nil); err != nil {
		if ctx.Err() != nil {
			return made, ctx.Err()
		}
		log.Warn().Err(err).Msg("The rebuilt session search index could not be filled now, so the background mending fills it, and searches " +
			"scan the messages it has yet to reach")
	}
	s.remend()
	return made, nil
}

// presentIndexes lists the search indexes whose table the file has
func presentIndexes(ctx context.Context, q querier) ([]index, error) {
	var out []index
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, i.table).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			out = append(out, i)
		}
	}
	return out, nil
}

// rebuild fills the index again from its view in the caller's transaction: it empties the index, then indexes every message its triggers
// keep in step, which leaves the messages a backfill under way has yet to reach to that backfill
func (i index) rebuild(ctx context.Context, q querier) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO `+i.table+`(`+i.table+`) VALUES ('delete-all')`); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO `+i.table+`(rowid, `+i.columns+`) SELECT id, `+i.columns+` FROM `+i.source+` WHERE `+untouched(i.prefix,
		"id"))
	return err
}

// RetrySearchRecovery makes one try at the rebuild of detached indexes that the open or a search or write that met damage put off, as the
// sessions.Searching contract says. It shares its backoff with the background mending, and a try that one of them is making already
// leaves the work to it. Once the indexes are attached again, the background mending fills them
func (s *store) RetrySearchRecovery(ctx context.Context) bool {
	if !s.retrying.mu.TryLock() {
		return false
	}
	defer s.retrying.mu.Unlock()
	db, done, err := s.read(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("The retry of the detached session search index rebuild could not read the database")
		return false
	}
	stale := s.isStale(ctx, db)
	done()
	if !stale {
		return false
	}
	attached, err := s.retryStale(ctx, &s.retrying.retry)
	if err != nil {
		log.Warn().Err(err).Msg("The retry of the detached session search index rebuild failed, and a later retry tries again")
		return false
	}
	if attached {
		s.remend()
	}
	return attached
}

// Starts mending the indexes in the background of a running server, when it has started
func (s *store) remend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spawn(s.mend)
}

// Indexing reports the backfill of the word, trigram and bigram indexes that is furthest from done, nil while none runs, as
// sessions.RebuildProgress gives it: its marker as stored and its highest id. The markers are read from one view of the database, without
// waiting for a write, and a view a chunk of a backfill cut into is read again once
func (s *store) Indexing(ctx context.Context) (*sessionsv1.Indexing, error) {
	var slowest *sessionsv1.Indexing
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			slowest = nil
			for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
				indexed, total, running, err := progressOf(ctx, q, i.prefix)
				if err != nil {
					return err
				}
				if running && (slowest == nil || float64(indexed)/float64(total) < float64(slowest.GetIndexed())/float64(slowest.GetTotal())) {
					slowest = sessions.RebuildProgress(indexed, total)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return slowest, nil
}

// gap returns the matches among the messages a backfill of the word index has yet to reach, found by scanning them for every word of the
// query, newest first: at most limit of them, and every one for a limit of -1
func (s *store) gap(ctx context.Context, db querier, query string, limit int, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	indexed, total, running, err := progressOf(ctx, db, wordBackfill)
	if err != nil || !running || limit == 0 {
		return nil, err
	}
	var words []string
	for _, token := range sessions.QueryTokens(query) {
		word := unspaced(strings.Trim(strings.Trim(token, `"`), "*"))
		if word != "" && !slices.Contains(scanSkipped, strings.ToUpper(word)) {
			words = append(words, word)
		}
	}
	if len(words) == 0 {
		return nil, nil
	}
	where := []string{"m.id > ? AND m.id <= ?"}
	args := []any{reached(indexed, total), total}
	for _, word := range words {
		where = append(where, anyColumn)
		args = append(args, likeArgs(word)...)
	}
	return s.like(ctx, db, words[0], where, args, "ORDER BY m.timestamp DESC, m.id DESC", false, page{limit: limit}, r)
}

// Hits of the index with those of the messages it has yet to reach after them, each message once, at most the limit, every one for a
// limit of -1
func merged(hits, more []*sessionsv1.Hit, limit int) []*sessionsv1.Hit {
	seen := map[int64]bool{}
	for _, hit := range hits {
		seen[hit.GetId()] = true
	}
	for _, hit := range more {
		if limit >= 0 && len(hits) >= limit {
			break
		}
		if !seen[hit.GetId()] {
			seen[hit.GetId()] = true
			hits = append(hits, hit)
		}
	}
	return hits
}

// Line telling how far a backfill got
func filled(label string, indexed, total int64) string {
	name := "the search index"
	switch {
	case strings.Contains(label, "trigram"):
		name = "the search index for East Asian text"
	case label == bigramIndex.table:
		name = "the search index for East Asian words"
	}
	// A backfill whose messages are all gone has nothing left to index, so it reads done, and the count it indexed never reads past the
	// messages there are, as upstream's _BackfillProgress.info tells it
	percent := int64(100)
	if total > 0 {
		percent = min(100, indexed*100/total)
	}
	return fmt.Sprintf("  Rebuilding %s: %d%% done, %s of %s messages.", name, percent, strs.Number(float64(min(indexed, total))),
		strs.Number(float64(total)))
}
