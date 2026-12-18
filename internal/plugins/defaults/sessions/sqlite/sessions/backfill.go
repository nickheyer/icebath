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

// state_meta marker prefixes for word, trigram, and bigram index backfills (tracking high_water and progress IDs).
const (
	wordBackfill    = "fts_rebuild"
	trigramBackfill = "fts_trigram_rebuild"
	bigramBackfill  = "fts_cjk_rebuild"
)

// state_meta keys tracking detached indexes after corruption and deferred rebuild state.
const (
	staleKey    = "fts_stale"
	deferralKey = "fts_rebuild_deferral"
)

// Backfill chunk sizing, target durations, and background rest multiplier.
const (
	firstChunk     = 500
	leastChunk     = 50
	mostChunk      = 100_000
	foregroundCost = 250 * time.Millisecond
	backgroundCost = 50 * time.Millisecond
	restFactor     = 4
	leastRest      = 200 * time.Millisecond
)

// rebuildLock is the lock file suffix beside the database used to serialize full search index rebuilds.
const rebuildLock = ".fts_rebuild.lock"

// Lock wait budgets: foreground/open rebuilds wait up to rebuildWait, and background retries fail immediately if locked.
const (
	rebuildWait = 120 * time.Second
	retryWait   = 0
)

// Background repair polling and exponential backoff bounds.
const (
	mendTick     = time.Minute
	retryFirst   = time.Minute
	retryLongest = time.Hour
)

// Thresholds for reaping orphaned servers and escalating blocked rebuild logs to futile status.
const (
	escalateAttempts = 3
	escalateAfter    = time.Minute
	futileAttempts   = 10
	futileAfter      = 30 * time.Minute
)

// Per-pass limits for FTS5 segment merges after writes.
const (
	mergePages    = 500
	mergeCommands = 4
)

// commandShown is the maximum command-line rune count logged for processes blocking a rebuild.
const commandShown = 120

// index describes an FTS table, its source view, and its backfill prefix. Its maintenance SQL comes from body and triggers.
type index struct {
	prefix, table, source, columns string
}

var (
	wordIndex    = index{wordBackfill, "messages_fts", "messages_fts_src", "content, tool_name, tool_calls"}
	trigramIndex = index{trigramBackfill, "messages_fts_trigram", "messages_fts_trigram_src", "content, tool_name"}
	bigramIndex  = index{bigramBackfill, "messages_fts_cjk", "messages_fts_cjk_src", "content, tool_name, tool_calls"}
)

// FTS indexes for East Asian text.
var eastAsian = []index{trigramIndex, bigramIndex}

// body returns the SQL creating i's source view and FTS table.
func (i index) body() string {
	switch i.prefix {
	case trigramBackfill:
		return trigramBody()
	case bigramBackfill:
		return bigramBody
	default:
		return ftsBody()
	}
}

// triggers returns the SQL creating the triggers that keep i in sync with messages.
func (i index) triggers() string {
	switch i.prefix {
	case trigramBackfill:
		return trigramTriggers()
	case bigramBackfill:
		return bigramTriggers()
	default:
		return ftsTriggers()
	}
}

// triggerNames returns all triggers maintaining i, including trigramSourceTrigger for the trigram view.
func (i index) triggerNames() []string {
	names := []string{i.table + "_insert", i.table + "_delete", i.table + "_update"}
	if i.prefix == trigramBackfill {
		names = append(names, trigramSourceTrigger)
	}
	return names
}

// owns reports whether name is i's view, FTS table, or one of its triggers.
func (i index) owns(name string) bool {
	name = strings.ToLower(name)
	return name == i.source || name == i.table || slices.Contains(i.triggerNames(), name)
}

// drop removes i's triggers, view, and FTS table, queueing shadow tables for chunked cleanup (trashIndex)
// to avoid holding the write lock during large drops.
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

// progressOf returns raw (indexed, total) backfill watermarks for prefix, or ok=false if total <= 0.
// Missing or unparseable progress markers default indexed to 0.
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

// reached clamps indexed into [0, total].
func reached(indexed, total int64) int64 {
	return min(max(indexed, 0), total)
}

// seed initializes backfill markers spanning all existing messages, or clears them when messages is empty.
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

// reseedLost resets an active backfill when its progress marker is missing or corrupt (upstream _reseed_missing_progress).
// It clears i before reseeding across all stored messages to avoid duplicate FTS entries.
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
	log.Warn().Str("index", i.table).Msg("Session search index backfill lost its progress marker, so it is restarting from an empty index")
	return seed(ctx, q, i.prefix)
}

// isStale checks the database stale marker and refreshes s.stale, falling back to the cached value on read failure.
func (s *store) isStale(ctx context.Context, q querier) bool {
	_, stale, err := meta(ctx, q, staleKey)
	if err != nil {
		return s.stale.Load()
	}
	s.stale.Store(stale)
	return stale
}

// remake recreates search indexes and triggers, drops orphan shadow tables, seeds backfills, and clears stale/deferral markers.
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
	if _, err := q.ExecContext(ctx, ftsSchema()); err != nil {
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
		if _, err := q.ExecContext(ctx, i.body()+i.triggers()); err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx, `DELETE FROM state_meta WHERE key IN (?, ?)`, staleKey, deferralKey)
	return err
}

// reindex recreates search indexes and triggers in one write transaction and seeds background backfills.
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

// reindexStale rebuilds detached indexes if staleKey is still set, returning whether indexes are attached afterward.
func (s *store) reindexStale(ctx context.Context) (bool, error) {
	if _, err := s.remakeStale(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// remakeStale recreates detached indexes only if staleKey is still present, returning how many indexes were created.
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
		log.Error().Err(err).Msg("Automatic rebuild of detached session search index failed. Writes continue detached and searches fall back " +
			"to scanning")
		return 0, err
	}
	s.stale.Store(false)
	if !rebuilt {
		return 0, nil
	}
	s.trigram.Store(cjk)
	s.bigram.Store(cjk)
	log.Warn().Msg("Recreated detached session search index and triggers. Searches fall back to scanning unindexed rows until backfill completes")
	if cjk {
		return 1 + len(eastAsian), nil
	}
	return 1, nil
}

// chunk indexes the next rows stored messages for i, advancing or clearing the progress watermark.
// Claiming the cursor inside each write transaction lets multiple processes backfill concurrently without duplicates.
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

// backfillRows counts stored messages up to total and those already indexed up to indexed using the covering index.
func (s *store) backfillRows(ctx context.Context, indexed, total int64) (int64, int64, error) {
	var all, done int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(id <= ?), 0) FROM messages WHERE +id <= ?`, indexed, total).Scan(&all, &done)
	})
	return all, done, err
}

// fill runs all pending backfills to completion using adaptive chunk sizing (pacer) so multiple processes can share work without
// duplicate indexing. Background fills pace slowly to avoid impacting concurrent writes, while foreground fills pace down only when other
// file holders are detected. progress receives cumulative stored-message counts after each chunk.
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

// unmended reports whether indexes are detached (stale) or have an incomplete backfill.
func (s *store) unmended(ctx context.Context, q querier) (bool, bool, error) {
	stale := s.isStale(ctx, q)
	for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
		if _, _, running, err := progressOf(ctx, q, prefix); err != nil || running {
			return stale, running, err
		}
	}
	return stale, false, nil
}

// retry tracks backoff state for rebuilding detached indexes and retrying failed fills/cleanups.
type retry struct {
	after     time.Time
	interval  time.Duration
	pids      []int
	fillAfter time.Time
	fillWait  time.Duration
}

// recoveryRetry synchronizes and shares detached-index rebuild backoff between background repair and RetrySearchRecovery.
type recoveryRetry struct {
	mu    sync.Mutex
	retry retry
}

// mend runs background repair loops on mendTick until indexes are healthy, backfilled, and shadow trash is cleared.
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
			log.Warn().Err(err).Msg("Rebuilding the session search index failed. Searches scan messages until it succeeds")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(mendTick):
		}
	}
}

// needs reads stale and backfill status from a consistent snapshot, retrying once on concurrent write contention.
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

// mendOnce performs one background repair pass (rebuilding detached indexes, filling backfills, and dropping trash tables),
// returning true when no search index work remains.
func (s *store) mendOnce(ctx context.Context, r *retry) (bool, error) {
	stale, running, err := s.needs(ctx)
	if err != nil {
		return false, err
	}
	trash, err := s.hasTrash(ctx)
	if err != nil || !stale && !running && !trash {
		return err == nil, err
	}
	// Heavy index maintenance yields on battery when configured while searches fall back to scanning.
	if power.Wait(ctx, s.config, power.Indexing, "Session search indexing") != nil {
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

// retryStale attempts a detached-index rebuild when backoff expires or the blocking PID set changes, resetting backoff on halt.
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

// recoverStale rebuilds detached indexes if no other process has the database open and this process acquires the rebuild lock.
func (s *store) recoverStale(ctx context.Context, r *retry) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	// Capturing the path used by this read connection guards against a concurrent move replacing s.path later.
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
		log.Warn().Msg("Detached session search index rebuild deferred because another process owns the rebuild lock. Writes continue and " +
			"searches scan messages")
		return false, nil
	}
	defer release()
	return s.reindexStale(ctx)
}

// blockage records the external holder PIDs initially found and those remaining after reaping idle orphan servers.
type blockage struct {
	scanned []int
	holders []holder
	found   bool
}

// blockers scans for external processes holding the database or WAL open, reaping idle orphans once deferrals escalate.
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
			log.Error().Ints("processes", reaped).Int64("deferrals", next.Attempts).Msg("Stopped idle orphaned icebath servers that were " +
				"blocking the session search index rebuild. Rechecking remaining database holders")
			b.holders = foreignHolders(path)
		}
	}
	return b
}

// deferral tracks how long external processes have blocked a detached search index rebuild.
// Field order matches sorted JSON keys.
type deferral struct {
	Attempts        int64   `json:"attempts"`
	FirstSeen       float64 `json:"first_seen"`
	Futile          bool    `json:"futile"`
	Holders         []int   `json:"holder_pids"`
	HoldersAttempts int64   `json:"holders_attempts"`
	HoldersSince    float64 `json:"holders_since"`
	LastSeen        float64 `json:"last_seen"`
}

// escalated reports whether deferrals exceeded threshold count and duration to reap orphans and log errors.
func (d deferral) escalated() bool {
	return d.Attempts >= escalateAttempts && d.LastSeen-d.FirstSeen >= escalateAfter.Seconds()
}

// weighDeferral advances the JSON deferral state for the current scan, resetting corrupt objects or changed PID sets.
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

// recordFloat parses a numeric JSON value like Python float(), returning fallback when absent or false when non-numeric.
func recordFloat(record *jsonx.Object, key string, fallback float64) (float64, bool) {
	value, ok := record.Get(key)
	if !ok {
		return fallback, true
	}
	f, err := jsonx.PyFloat(value)
	return f, err == nil
}

// recordInt parses an integer JSON value like Python int(), returning 0 when absent or false when invalid or out of range.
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

// recordDeferral reads, updates, and persists the rebuild deferral state in state_meta.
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

// tellDeferral logs blocked rebuild status as a warning and logs escalated or futile errors when thresholds are crossed.
func tellDeferral(record deferral, holders []holder) {
	switch {
	case record.Futile:
		named := make([]string, len(record.Holders))
		for i, pid := range record.Holders {
			line := []rune(commandLine(pid))
			named[i] = fmt.Sprintf("process %d: %s", pid, string(line[:min(len(line), commandShown)]))
		}
		log.Error().Int64("deferrals", record.HoldersAttempts).Str("for", strs.Rounded(time.Duration((record.LastSeen-record.HoldersSince)*1e9))).
			Strs("holders", named).Msgf("The same processes have blocked the session search index rebuild past the futile threshold. "+
			"Stop only those external processes. This process remains running and will rebuild within %s after they release the file. "+
			"Also reported by doctor", strs.Rounded(retryFirst))
	case record.escalated():
		log.Error().Int64("deferrals", record.Attempts).Strs("holders", describeBlockers(holders)).Msg("External processes are still blocking " +
			"the session search index rebuild. Stop them for automatic recovery, or stop all instances and run Rebuild search in /storage. " +
			"Also reported by doctor")
	}
	log.Warn().Int64("deferral", record.Attempts).Strs("holders", describeBlockers(holders)).Msg("Deferred detached session search index " +
		"rebuild because other processes have the database or logs open. Writes continue and searches scan messages")
}

// describeBlockers formats blocking holder entries for logging.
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

// holderPIDs returns sorted unique positive PIDs from holders.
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

// admission acquires the exclusive rebuild lock file beside path, waiting up to wait and breaking dead-process locks.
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
		log.Warn().Str("lock", lock).Err(err).Msg("Failed to acquire session search index rebuild lock, deferring rebuild")
	case holder != nil && holder.PID == os.Getpid():
		log.Debug().Str("lock", lock).Msg("Session search index rebuild lock already owned by this process, skipping duplicate rebuild")
	case wait <= 0:
		log.Info().Str("lock", lock).Str("holder", holder.String()).Msg("Another process is rebuilding the session search index, deferring retry")
	default:
		log.Warn().Str("lock", lock).Str("holder", holder.String()).Str("waited", strs.Rounded(wait)).Msg("Timed out waiting for session " +
			"search index rebuild lock, deferring rebuild")
	}
	return func() {}, false
}

// detach drops FTS triggers and marks staleKey in one write transaction so writes proceed and searches fall back to scans
// until indexes are rebuilt, avoiding writes to halted databases.
func (s *store) detach(ctx context.Context, cause error) error {
	db, err := s.open(ctx)
	if err != nil {
		log.Error().Err(err).AnErr("damage", cause).Msg("Failed to detach corrupt session search index because database could not be opened for write")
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
			for _, trigger := range indexTriggers() {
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
		log.Error().Err(err).AnErr("damage", cause).Msg("Failed to detach corrupt session search index, failing write")
		return cause
	}
	s.stale.Store(true)
	log.Error().Err(cause).Msg("Session search index is corrupt. Messages are preserved and searches scan them until background rebuild completes")
	s.remend()
	return nil
}

// mergeIndexes runs bounded FTS5 merge passes across present search index tables to limit segment fragmentation.
func mergeIndexes(ctx context.Context, db *sql.DB, pages, commands int) (int, error) {
	if pages <= 0 || commands <= 0 {
		return 0, fmt.Errorf("search index merge requires positive page and command counts, got %d and %d", pages, commands)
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

// queryable reports whether table responds to a zero-row SELECT.
func queryable(ctx context.Context, q querier, table string) bool {
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM `+table+` LIMIT 0`)
	if err != nil {
		return false
	}
	return rows.Close() == nil
}

// totalChanges returns the SQLite connection's total_changes() count.
func totalChanges(ctx context.Context, q querier) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n)
	return n, err
}

// RebuildSearch rebuilds attached search indexes in place while preserving active backfill watermarks,
// and recreates, attaches, and backfills any detached indexes (per sessions.Searching).
func (s *store) RebuildSearch(ctx context.Context) (int, error) {
	path, err := s.openPath(ctx)
	if err != nil {
		return 0, err
	}
	if err := s.health(); err != nil {
		return 0, err
	}
	if holders := foreignHolders(path); len(holders) > 0 {
		log.Warn().Strs("holders", describeBlockers(holders)).Msg("Skipped session search index rebuild because other processes have the " +
			"database or logs open. Writes continue")
		return 0, nil
	}
	release, admitted := admission(ctx, path, rebuildWait)
	if !admitted {
		return 0, nil
	}
	defer release()
	// Re-check file health in case the store was halted while waiting for the lock.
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
			log.Error().Str("index", i.table).Err(err).Msg("Failed to rebuild session search index due to database corruption. " +
				"Run Repair in /storage")
		} else {
			log.Warn().Str("index", i.table).Err(err).Msg("Failed to rebuild session search index")
		}
	}
	// If rebuilding an index triggered corruption and detached indexes, recreate all indexes cleanly.
	if rebuilt < len(present) && s.stale.Load() {
		return s.remakeWhole(ctx)
	}
	return rebuilt, nil
}

// remakeWhole recreates detached indexes under the caller's rebuild lock and populates them immediately.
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
		log.Warn().Err(err).Msg("Failed to populate rebuilt session search index immediately. Background repair will fill it while searches " +
			"scan unindexed rows")
	}
	s.remend()
	return made, nil
}

// presentIndexes returns the search indexes that currently have FTS tables in the database.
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

// rebuild clears and repopulates i from its source view within a single transaction, leaving rows above any pending backfill watermark.
func (i index) rebuild(ctx context.Context, q querier) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO `+i.table+`(`+i.table+`) VALUES ('delete-all')`); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO `+i.table+`(rowid, `+i.columns+`) SELECT id, `+i.columns+` FROM `+i.source+` WHERE `+untouched(i.prefix,
		"id"))
	return err
}

// RetrySearchRecovery attempts one detached-index rebuild if backoff allows, sharing backoff state with background repair.
func (s *store) RetrySearchRecovery(ctx context.Context) bool {
	if !s.retrying.mu.TryLock() {
		return false
	}
	defer s.retrying.mu.Unlock()
	db, done, err := s.read(ctx)
	if err != nil {
		log.Debug().Err(err).Msg("Detached session search index rebuild retry could not read database")
		return false
	}
	stale := s.isStale(ctx, db)
	done()
	if !stale {
		return false
	}
	attached, err := s.retryStale(ctx, &s.retrying.retry)
	if err != nil {
		log.Warn().Err(err).Msg("Detached session search index rebuild retry failed, and will retry later")
		return false
	}
	if attached {
		s.remend()
	}
	return attached
}

// remend schedules background search index repair if the server lifecycle is active.
func (s *store) remend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spawn(s.mend)
}

// Indexing returns progress for the slowest active backfill, or nil when all backfills are complete.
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

// gap scans unindexed messages within the active word backfill range matching every query term, ordered newest first.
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

// merged appends deduplicated gap hits onto hits, bounded by limit (-1 means unlimited).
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

// filled formats a progress status line for a backfill (upstream _BackfillProgress.info).
func filled(label string, indexed, total int64) string {
	name := "the search index"
	switch {
	case strings.Contains(label, "trigram"):
		name = "the search index for East Asian text"
	case label == bigramIndex.table:
		name = "the search index for East Asian terms"
	}
	// Treat total == 0 as 100% done and cap indexed at total (upstream _BackfillProgress.info).
	percent := int64(100)
	if total > 0 {
		percent = min(100, indexed*100/total)
	}
	return fmt.Sprintf("  Rebuilding %s: %d%% done, %s of %s messages.", name, percent, strs.Number(float64(min(indexed, total))),
		strs.Number(float64(total)))
}
