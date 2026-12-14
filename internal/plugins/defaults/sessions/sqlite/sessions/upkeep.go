package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// vacuumFreelist is the freelist ratio above which automatic cleanup runs VACUUM.
const vacuumFreelist = 0.25

// upkeepLease is the startup watchdog lease duration per maintenance step.
const upkeepLease = 15 * time.Minute

// Background server maintenance intervals: upkeepTick recovers dead-process work, compacts settled results, and retries deferred FTS
// rebuilds; tidyEvery triggers periodic archiving, pruning, and VACUUM.
const (
	upkeepTick = time.Minute
	tidyEvery  = time.Hour
)

func (s *store) Stats(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error) {
	out, err := s.counted(ctx, profile)
	if err != nil {
		return nil, err
	}
	if out.Indexing, err = s.Indexing(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// counted gathers session/message counts (across all profiles when profile is ""), source counts, file sizes, and SQLite file metadata.
func (s *store) counted(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()
	out := &sessionsv1.StatsResponse{Path: path, Profile: profile}
	// Empty profile aggregates across all profiles.
	of, args := "", []any{}
	if profile != "" {
		of, args = " WHERE profile = ?", []any{profile}
	}
	// Sum trigger-maintained stored_messages rather than scanning the messages table.
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(stored_messages), 0) FROM sessions`+of, args...).Scan(&out.Sessions,
		&out.Messages); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT source, COUNT(*) FROM sessions`+of+` GROUP BY source ORDER BY COUNT(*) DESC, source`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		count := &sessionsv1.SourceCount{}
		if err := rows.Scan(&count.Source, &count.Sessions); err != nil {
			return nil, err
		}
		out.Sources = append(out.Sources, count)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, file := range []string{path, path + "-wal", path + "-shm"} {
		if info, err := os.Stat(file); err == nil {
			out.Bytes += info.Size()
		}
	}
	fileFacts(ctx, path, out)
	return out, nil
}

func (s *store) ExportSafe(ctx context.Context, id string, most int64) (int64, error) {
	if most < 0 {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "max_messages", "max_messages must be 0 or greater")
	}
	if most == 0 {
		return 0, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	var count int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM messages WHERE session_id = ? LIMIT ?)`, id, most+1).Scan(
		&count); err != nil {
		return 0, err
	}
	if count > most {
		return count, sessions.TooLarge(id, count, most)
	}
	return count, nil
}

// statsWait is the busy timeout for individual database stat probes.
const statsWait = 2 * time.Second

// fileFact executes read on a short-lived read-only connection tracked via trackRepair, returning whether it succeeded. Each stat uses an
// independent connection so one failure leaves other stats intact.
func fileFact(ctx context.Context, path string, read func(db *sql.DB) error) bool {
	uri, err := sqlitex.URI(path, fmt.Sprintf("mode=ro&_pragma=busy_timeout(%d)&_pragma=query_only(1)", statsWait.Milliseconds()))
	if err != nil {
		return false
	}
	defer trackRepair(path)()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := read(db); err != nil {
		// Missing state_meta keys simply indicate unset metrics and do not require logging.
		if !errors.Is(err, sql.ErrNoRows) {
			log.Debug().Err(err).Str("path", path).Msg("Failed to read session database statistic")
		}
		return false
	}
	return true
}

// metaNumber reads an integer state_meta value for key.
func metaNumber(ctx context.Context, q querier, key string) (int64, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = ?`, key).Scan(&raw); err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
}

// fileFacts populates SQLite page, WAL, journal_mode, search table, teardown, and rebuild stats in out without acquiring a write lock.
func fileFacts(ctx context.Context, path string, out *sessionsv1.StatsResponse) {
	pragma := func(name string) *int64 {
		var n int64
		if fileFact(ctx, path, func(db *sql.DB) error { return db.QueryRowContext(ctx, "PRAGMA "+name).Scan(&n) }) {
			return &n
		}
		return nil
	}
	out.PageCount, out.PageSize, out.FreelistCount = pragma("page_count"), pragma("page_size"), pragma("freelist_count")
	if out.PageCount != nil && out.PageSize != nil {
		logical := *out.PageCount * *out.PageSize
		out.LogicalSizeBytes = &logical
	}
	if info, err := os.Stat(path + "-wal"); err == nil {
		written := info.Size()
		out.WalSizeBytes = &written
	} else if errors.Is(err, fs.ErrNotExist) {
		none := int64(0)
		out.WalSizeBytes = &none
	}
	var mode string
	if fileFact(ctx, path, func(db *sql.DB) error { return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) }) {
		out.JournalMode = strings.ToLower(mode)
	}
	var tables []string
	if fileFact(ctx, path, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (`+marks(len(searchTables))+`)`,
			nameArgs(searchTables)...)
		if err != nil {
			return err
		}
		tables, err = collect(rows)
		return err
	}) {
		for _, table := range searchTables {
			if slices.Contains(tables, table) {
				out.SearchTables = append(out.SearchTables, table)
			}
		}
	} else {
		// Distinguish a failed table probe from a database with zero search tables.
		out.SearchTablesUnknown = true
	}
	var teardown bool
	if fileFact(ctx, path, func(db *sql.DB) error {
		var err error
		teardown, err = trashed(ctx, db)
		return err
	}) {
		out.SearchTeardownPending = teardown
	}
	out.Rebuild = rebuildFacts(ctx, path)
}

// rebuildFacts reads FTS backfill progress, high-water markers, pending status, and deferral metadata from state_meta.
func rebuildFacts(ctx context.Context, path string) *sessionsv1.Rebuild {
	out := &sessionsv1.Rebuild{}
	number := func(key string) *int64 {
		var n int64
		if fileFact(ctx, path, func(db *sql.DB) error {
			var err error
			n, err = metaNumber(ctx, db, key)
			return err
		}) {
			return &n
		}
		return nil
	}
	out.Progress, out.HighWater = number(wordBackfill+"_progress"), number(wordBackfill+"_high_water")
	var pending bool
	if fileFact(ctx, path, func(db *sql.DB) error {
		for _, prefix := range []string{wordBackfill, trigramBackfill, bigramBackfill} {
			raw, marked, err := meta(ctx, db, prefix+"_high_water")
			if err != nil {
				return err
			}
			high, unread := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if !marked || unread != nil {
				continue
			}
			raw, _, err = meta(ctx, db, prefix+"_progress")
			if err != nil {
				return err
			}
			done, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if done < high {
				pending = true
				return nil
			}
		}
		return nil
	}) {
		out.Pending = pending
	}
	var raw string
	if fileFact(ctx, path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = ? LIMIT 1`, deferralKey).Scan(&raw)
	}) {
		if value, err := jsonx.DecodeLoose([]byte(raw)); err == nil {
			if _, object := value.(*jsonx.Object); object {
				out.Deferral = raw
			}
		}
	}
	return out
}

// nameArgs converts a string slice to []any for SQL parameter binding.
func nameArgs(names []string) []any {
	out := make([]any, len(names))
	for i, name := range names {
		out[i] = name
	}
	return out
}

// Start launches background FTS repair, upkeep ticks, and periodic housekeeping goroutines until ctx is canceled or Close is called.
func (s *store) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ending != nil {
		s.ending()
	}
	s.background, s.ending = context.WithCancel(ctx)
	s.spawn(s.mend)
	s.spawn(s.upkeep)
	s.spawn(s.tidy)
}

// spawn starts work in a tracked background goroutine under s.background. Caller must hold s.mu.
func (s *store) spawn(work func(ctx context.Context)) {
	ctx := s.background
	if ctx == nil {
		return
	}
	s.errands.Add(1)
	go func() {
		defer s.errands.Done()
		work(ctx)
	}()
}

// upkeep runs s.tick immediately and then every upkeepTick until ctx ends, isolated from housekeeping locks or wall-power waits.
func (s *store) upkeep(ctx context.Context) {
	ticker := time.NewTicker(upkeepTick)
	defer ticker.Stop()
	for {
		s.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// tick recovers ended-process epochs, compacts one batch of settled inputs past the retry horizon, and retries deferred FTS rebuilds.
func (s *store) tick(ctx context.Context) {
	if err := s.takeOverEnded(ctx); noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Failed to take over work from ended icebath processes")
	}
	// Compact settled input results past the retry horizon in bounded batches.
	if n, err := s.CompactSettled(ctx); noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Failed to compact settled input results")
	} else if n > 0 {
		log.Debug().Int("compacted", n).Msg("Compacted settled input results past retry horizon")
	}
	// Retry rebuilding search indexes detached after corruption once backoff allows.
	s.RetrySearchRecovery(ctx)
}

// tidy runs periodic housekeeping every tidyEvery and logs a one-time notice if an FTS rebuild is incomplete.
func (s *store) tidy(ctx context.Context) {
	ticker := time.NewTicker(tidyEvery)
	defer ticker.Stop()
	for first := true; ; first = false {
		if err := s.housekeeping(ctx); noteworthy(ctx, err) {
			log.Warn().Err(err).Msg("Session database housekeeping failed")
		}
		if first {
			s.notice(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// noteworthy reports whether err should be logged, ignoring context cancellation and store halt errors.
func noteworthy(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && !errors.Is(err, sessions.ErrHalted)
}

// housekeeping runs one locked pass to auto-archive idle sessions, auto-prune old sessions, and collect orphaned spillover tool files.
func (s *store) housekeeping(ctx context.Context) error {
	file, err := s.file()
	if err != nil {
		return err
	}
	interval := s.config.GetDuration(sessionsconfig.MinIntervalHours)
	// Serialize housekeeping across processes with a non-blocking lock.
	return sqlitex.Locked(file+housekeepingLock, 0, func(locked bool) error {
		if !locked {
			return nil
		}
		if s.config.GetBool(sessionsconfig.AutoArchive) {
			if err := s.autoArchive(ctx, s.config.GetDuration(sessionsconfig.AutoArchiveDays), interval); noteworthy(ctx, err) {
				log.Warn().Err(err).Msg("Session auto-archive failed")
			}
		}
		var pruned error
		if s.config.GetBool(sessionsconfig.AutoPrune) {
			pruned = s.autoPrune(ctx, s.config.GetDuration(sessionsconfig.RetentionDays), interval)
		}
		// Collect spillover files left behind by deleted sessions on every cleanup pass.
		tools.CollectSpill(ctx, s.config, s)
		return pruned
	})
}

// stamped reads a state_meta string value for key.
func (s *store) stamped(ctx context.Context, key string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return meta(ctx, db, key)
}

// autoPrune deletes sessions inactive past keep, sweeps stale open empty sessions, and vacuums when eligible.
func (s *store) autoPrune(ctx context.Context, keep, interval time.Duration) error {
	at := now()
	if last, ok, err := s.stamped(ctx, "last_auto_prune"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	// Wait for wall power under the indexing power policy before rewriting the database.
	if power.Wait(ctx, s.config, power.Indexing, "Cleaning up session database") != nil {
		return nil
	}
	watchdog := launch.StartupOf(ctx)
	watchdog.Lease(upkeepLease, "sessions_auto_prune")
	cutoff := fromSeconds(at - keep.Seconds())
	// Archived sessions age out under the same retention cutoff as active sessions.
	result, err := s.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(cutoff), IncludeArchived: true}})
	if err != nil {
		return err
	}
	// Sweep stale open empty sessions; failures do not block VACUUM or timestamp updates.
	watchdog.Lease(upkeepLease, "sessions_auto_open_empty_reap")
	reaped, _, err := s.sweepRows(ctx, staleOpenRule(""), false)
	if noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Failed to remove stale open empty sessions")
	}
	if len(reaped) > 0 {
		log.Info().Int("removed", len(reaped)).Msg("Session auto-maintenance removed open empty sessions")
	}
	vacuumed := false
	last, ok, err := s.stamped(ctx, "last_vacuum")
	if err != nil {
		return err
	}
	since, valid := elapsed(at, last, ok)
	due := !valid || since >= s.config.GetDuration(sessionsconfig.MinVacuumIntervalDays).Seconds()
	if s.config.GetBool(sessionsconfig.VacuumAfterPrune) && result.GetDeleted()+int32(len(reaped)) > 0 && due {
		ratio, known := s.freelist(ctx)
		// Only run VACUUM when no other process or concurrent writer holds the database file.
		switch holders := s.vacuumBlockers(s.currentPath()); {
		case len(holders) > 0:
			log.Debug().Int("holders", len(holders)).Msg("Session auto-maintenance: skipping VACUUM while other processes are connected")
		case known && ratio <= vacuumFreelist:
			log.Debug().Msgf("Session auto-maintenance: skipping VACUUM, only %.1f%% of pages reclaimable (threshold %.0f%%)", ratio*100,
				vacuumFreelist*100)
		case s.writerElsewhere(ctx):
			log.Debug().Msg("Session auto-maintenance: skipping VACUUM while another connection writes to the store")
		default:
			watchdog.Lease(upkeepLease, "sessions_auto_vacuum")
			if _, err := s.vacuum(ctx); err != nil {
				log.Warn().Err(err).Msg("Session database VACUUM failed")
			} else {
				vacuumed = true
				if err := s.write(ctx, func(tx *sql.Tx) error { return setMeta(ctx, tx, "last_vacuum", strconv.FormatFloat(at, 'f', -1, 64)) }); err != nil {
					log.Warn().Err(err).Msg("Session database VACUUM failed")
				}
			}
		}
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		return setMeta(ctx, tx, "last_auto_prune", strconv.FormatFloat(at, 'f', -1, 64))
	}); err != nil {
		return err
	}
	if result.GetDeleted() > 0 {
		log.Info().Int32("pruned", result.GetDeleted()).Dur("inactive", keep).Bool("vacuumed", vacuumed).
			Msg("Session auto-maintenance pruned inactive sessions")
	}
	return nil
}

// elapsed returns seconds since raw timestamp, or false if unset or unparseable.
func elapsed(at float64, raw string, ok bool) (float64, bool) {
	if !ok || raw == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, false
	}
	return at - value, true
}

// freelist returns the ratio of free pages to total pages, or false if unavailable.
func (s *store) freelist(ctx context.Context) (float64, bool) {
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, false
	}
	defer done()
	var pages, free int64
	if db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) != nil || db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&free) != nil {
		return 0, false
	}
	if pages == 0 {
		return 0, true
	}
	return float64(free) / float64(pages), true
}

// vacuum optimizes search indexes, checkpoints WAL, runs VACUUM, and updates tracked file/log identities, returning merged index count.
// Refuses halted stores so damaged or replaced files are never rewritten.
func (s *store) vacuum(ctx context.Context) (int, error) {
	if err := s.health(); err != nil {
		return 0, err
	}
	db, done, err := s.writing(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	merged := s.optimizeIndexes(ctx, db)
	conn, err := db.Conn(ctx)
	if err != nil {
		return merged, translate(s.currentPath(), err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("WAL checkpoint (PASSIVE) before VACUUM failed")
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return merged, translate(s.currentPath(), err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		log.Debug().Err(err).Msg("WAL checkpoint (TRUNCATE) after VACUUM failed")
	}
	s.mu.Lock()
	if info, err := os.Stat(s.path); err == nil {
		s.dev, s.ino = identity(s.path, info)
	}
	s.recordLog(s.path)
	s.mu.Unlock()
	return merged, nil
}

// optimizeIndexes merges each FTS index into one segment and returns the count of successful optimizations.
func (s *store) optimizeIndexes(ctx context.Context, db *sql.DB) int {
	if s.isStale(ctx, db) {
		return 0
	}
	merged := 0
	for _, table := range s.indexes() {
		err := s.once(ctx, db, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "INSERT INTO "+table+"("+table+") VALUES ('optimize')")
			return err
		})
		if err != nil {
			log.Warn().Str("index", table).Err(err).Msg("Search index optimize failed")
			continue
		}
		merged++
	}
	return merged
}

// notice logs a warning if a large database has an incomplete search index rebuild or pending trash teardown.
func (s *store) notice(ctx context.Context) {
	if s.config.GetString(sqliteconfig.FTSOptimizeNotice) == sqliteconfig.Off {
		return
	}
	path := s.currentPath()
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() < 512<<20 {
		return
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return
	}
	defer done()
	if work, err := s.searchWork(ctx, db); err == nil && (work.resume != "" || work.trash) {
		log.Warn().Msg("Previous session search index rebuild was interrupted. Search still works; run Rebuild search in /storage to finish it.")
	}
}
