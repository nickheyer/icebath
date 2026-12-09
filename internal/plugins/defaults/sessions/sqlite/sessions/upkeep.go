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

// vacuumFreelist is the share of free pages that a database must exceed before automatic cleanup compacts it
const vacuumFreelist = 0.25

// upkeepLease is the progress lease each step of the cleanup takes from the startup watchdog, since the step waits on the disk
const upkeepLease = 15 * time.Minute

// Spacing of the background work of a running server: the housekeeping tick, which takes over the work of processes that ended, compacts
// the results of settled inputs and retries the rebuild of set-aside search indexes, and the wait between two cleanups, whose steps their
// own settings space further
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

// counted returns how many sessions and messages the store keeps for the profile, or for every profile when profile is empty, where the
// sessions came from, the size of the store files, and the statistics of the database file that fileFacts reads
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
	// An empty profile counts every profile's sessions
	of, args := "", []any{}
	if profile != "" {
		of, args = " WHERE profile = ?", []any{profile}
	}
	// The triggers keep a stored message count on every session, so the sum does not read the messages themselves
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
		return 0, fault.Refuse(fault.ReasonInvalidParams, "max_messages", "the most messages an export takes can't be below 0")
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

// statsWait is how long each read of a statistic of the database file waits for a connection that holds the database, short enough for a
// live database whose writer holds the lock
const statsWait = 2 * time.Second

// fileFact runs read on a connection of its own to the database at path, which can't write, never makes the file and waits statsWait at
// most for a connection that holds the database, and reports whether the read succeeded. Each statistic comes from a connection of its
// own, so a statistic whose read fails, the open of its connection included, stays unset and leaves every other one as it reads. The
// connection counts as open on the file until it closes, so no raw read of the file's bytes in this process runs under it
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
		// A key that state_meta does not keep is a statistic the file records none of, which needs no line in the log
		if !errors.Is(err, sql.ErrNoRows) {
			log.Debug().Err(err).Str("path", path).Msg("A statistic of the session database could not be read")
		}
		return false
	}
	return true
}

// metaNumber reads the state_meta value under the key as a whole number, failing for a key that is not there and for a value that is not
// a whole number
func metaNumber(ctx context.Context, q querier, key string) (int64, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT value FROM state_meta WHERE key = ?`, key).Scan(&raw); err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
}

// fileFacts reads the statistics of the database file at path into out, each one read on its own and left unset when its read fails,
// without the store's connections and without a write lock, so they come back for a live database and for one the store refuses writes
// to: the page count, the page size and the free pages, the logical size they make, the size of the write-ahead log, which needs no
// connection and is zero when there is no log, the journal mode the file reports, the search index tables the schema catalog lists, read
// from the catalog alone so a damaged index never fails them, with SearchTablesUnknown set when that read fails, and the state of the
// search index rebuild that state_meta keeps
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
		// A list can't be left unset, so a failed read says so apart from a file that holds no search table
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

// rebuildFacts reads the state of the search index rebuild, each part on its own: the id the backfill of the word index got to and the
// highest id it indexes, each unset when it is not there or is not a whole number, whether rebuild work is pending, and the record of a
// rebuild of detached indexes that other holders of the file keep waiting, as stored when it reads as a JSON object and empty otherwise.
// The rebuild has messages left while a backfill of any index has a highest id recorded and has yet to reach it, a highest id that is not
// a whole number meaning none runs and a progress marker that is not there or not a whole number meaning none was made; a read of that
// state that fails reads as no messages left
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

// nameArgs returns the names as query arguments
func nameArgs(names []string) []any {
	out := make([]any, len(names))
	for i, name := range names {
		out[i] = name
	}
	return out
}

// Start runs the background work of a long-lived server until ctx ends or Close. It mends the search index. It runs the housekeeping tick
// at once and then every upkeepTick, so the work of a process that ended is taken over even when no other process begins an epoch or writes
// one of its sessions. It runs the cleanup at once and then every tidyEvery, so a server that runs for days still archives idle sessions,
// deletes old sessions and compacts the file, each step only when its setting asks for it and its spacing allows it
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

// spawn runs work on a goroutine of its own under the context of the server's background work, which Close ends and waits for. Nothing
// runs before the server starts or once Close ended that work. The caller holds mu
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

// upkeep runs the housekeeping tick of a running server at once and then every upkeepTick until ctx ends. A tick that outlasts the period
// is followed by the next one at once. It runs apart from the cleanup, which can wait a long time for wall power or for the maintenance
// lock, so the takeover of a process that ended never waits for it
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

// tick runs one housekeeping tick. It takes over the live epoch of every process that ended, with everything that process held, then
// compacts one bounded batch of the results that settled inputs keep past the retry horizon, and then retries the rebuild of the search
// indexes that this or another process set aside after damage, as upstream's gateway housekeeping retries the deferred rebuild on every
// tick. It needs no maintenance lock: each step reads first and writes only when it has work, so a quiet tick writes nothing, and each
// write checks its rows again, so two processes never take over one epoch or compact one result twice
func (s *store) tick(ctx context.Context) {
	if err := s.takeOverEnded(ctx); noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Taking over the work of icebath processes that ended failed")
	}
	// The results that settled inputs keep past the retry horizon lose their transcript copies, one bounded pass for each tick
	if n, err := s.CompactSettled(ctx); noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Compacting the results of settled inputs failed")
	} else if n > 0 {
		log.Debug().Int("compacted", n).Msg("Compacted the results of settled inputs past the retry horizon")
	}
	// Indexes that this or another process set aside after damage are made again here once the backoff the store keeps allows, without
	// waiting for the rebuild lock, so a server that opened the file long ago still recovers full text search; a tick while the indexes
	// serve reads one state_meta key
	s.RetrySearchRecovery(ctx)
}

// tidy runs the cleanup of a running server at once and then every tidyEvery until ctx ends, each run after the one before it ended. After
// the first run it warns about a search index rebuild left unfinished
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

// noteworthy reports whether the failure of a background step goes to the log. A step cut short by the end of the server says nothing,
// and neither does a step refused because the store stopped saving, which the store logged when it stopped
func noteworthy(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() == nil && !errors.Is(err, sessions.ErrHalted)
}

// housekeeping runs one cleanup: it archives idle sessions and deletes old sessions, then compacts the file, as the settings ask, and then
// it collects the saved tool results that removed sessions left behind. One process at a time cleans the store, and a cleanup that finds
// another one running leaves the work to it
func (s *store) housekeeping(ctx context.Context) error {
	file, err := s.file()
	if err != nil {
		return err
	}
	interval := s.config.GetDuration(sessionsconfig.MinIntervalHours)
	// One process at a time tidies the store, and the other processes leave the work to that process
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
			// How long a session sits unused before it is deleted, the default for a length under 0
			pruned = s.autoPrune(ctx, s.config.GetDuration(sessionsconfig.RetentionDays), interval)
		}
		// Every cleanup takes up the saved tool results that removed sessions pointed at, also one that removed nothing, so a candidate that
		// the collection after a delete could not take goes on a later cleanup
		tools.CollectSpill(ctx, s.config, s)
		return pruned
	})
}

// stamped returns a time stored in the database under the key, and false when the key was never set
func (s *store) stamped(ctx context.Context, key string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return meta(ctx, db, key)
}

// autoPrune deletes sessions inactive past the keep time and the open empty sessions that runs left, then compacts the file when enough of
// it is free. It runs once per interval, and a failed removal of the open empty sessions stops neither the compaction nor the stamp
func (s *store) autoPrune(ctx context.Context, keep, interval time.Duration) error {
	at := now()
	if last, ok, err := s.stamped(ctx, "last_auto_prune"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	// Pruning and compacting rewrite the file, so they follow the On battery setting for indexing and wait for wall power. They do not run
	// when icebath stops during the wait
	if power.Wait(ctx, s.config, power.Indexing, "Tidying the session database") != nil {
		return nil
	}
	watchdog := launch.StartupOf(ctx)
	watchdog.Lease(upkeepLease, "sessions_auto_prune")
	cutoff := fromSeconds(at - keep.Seconds())
	// An archived session ages out as any other does, so the archive of idle sessions never keeps them past the retention
	result, err := s.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(cutoff), IncludeArchived: true}})
	if err != nil {
		return err
	}
	// Sessions removed before a failed write of the sweep count as freed, and the rest stay for the next run
	watchdog.Lease(upkeepLease, "sessions_auto_open_empty_reap")
	reaped, _, err := s.sweepRows(ctx, staleOpenRule(""), false)
	if noteworthy(ctx, err) {
		log.Warn().Err(err).Msg("Removing the open empty sessions that schedules and tools left failed")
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
		// A vacuum and the checkpoint after it retire the log generation that another holder of the file still reads, so it runs only with
		// no other holder there and, once the store closed its own connections, no other connection writing
		switch holders := s.vacuumBlockers(s.path); {
		case len(holders) > 0:
			log.Debug().Int("holders", len(holders)).Msg("Session auto-maintenance: skipping VACUUM while other processes hold the store")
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

// elapsed returns the seconds since a stored time, and false when the time is unset or unreadable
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

// freelist returns the share of free pages in the file, and false when the page counts cannot be read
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

// vacuum merges the search indexes, rewrites the file and returns how many indexes it merged. It checkpoints the write-ahead log before
// the rewrite and truncates the log after it, then records the identity of the file and of its logs again, since the truncate may give the
// log a new identity that the write path would otherwise take for a lost generation. A file the store refuses writes to is never
// rewritten: the rewrite reads every page and writes it back, which would spread the damage of a damaged file and change a file that is
// no longer the one the store opened. A failed merge is logged, and the rewrite still runs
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
		return merged, translate(s.path, err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("WAL checkpoint (PASSIVE) before VACUUM failed")
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return merged, translate(s.path, err)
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

// optimizeIndexes merges each search index into one segment and returns how many indexes it merged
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

// notice warns the user when the last search index rebuild on a large database was left unfinished, a backfill short of its end or the
// data tables of a replaced index still waiting to be cleared, and the notice setting is on
func (s *store) notice(ctx context.Context) {
	if s.config.GetString(sqliteconfig.FTSOptimizeNotice) == sqliteconfig.Off {
		return
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Size() < 512<<20 {
		return
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return
	}
	defer done()
	if work, err := s.searchWork(ctx, db); err == nil && (work.resume != "" || work.trash) {
		log.Warn().Msg("The last session search index rebuild was cut short. Search still works. Run Rebuild search in /storage " +
			"again to finish it.")
	}
}
