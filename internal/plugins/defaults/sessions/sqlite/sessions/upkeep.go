package sessions

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Share of pages a database must have free before automatic cleanup compacts it
const vacuumFreelist = 0.25

// Selection of a prune or archive over alias s: the newest session of each conversation the filter matches, those a live process runs only
// when asked, archived ones only when asked, pinned ones never unless asked. Every session of a conversation selected goes with it
func (s *store) selection(f *sessionsv1.Filter, keys []string) ([]string, []any) {
	where, args := s.where(f, true)
	where = append(where, "NOT "+continuedSQL("s"))
	if !f.GetIncludeOwned() && len(keys) > 0 {
		where = append(where, "s.owner NOT IN ("+marks(len(keys))+")")
		args = append(args, strings2any(keys)...)
		if other := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k == s.self() }); len(other) > 0 {
			where = append(where, "s.created_by NOT IN ("+marks(len(other))+")")
			args = append(args, strings2any(other)...)
		}
	}
	if !f.GetIncludeArchived() {
		where = append(where, "s.archived = 0")
	}
	if !f.GetIncludePinned() {
		where = append(where, "s.pinned = 0")
	}
	return where, args
}

// Sessions of a selection, least recently active first
func (s *store) candidates(ctx context.Context, q querier, where []string, args []any) ([]*sessionsv1.Session, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+columns+` FROM sessions s`+whereSQL(where)+` ORDER BY COALESCE(s.last_activity_at, s.started_at), s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Session
	for rows.Next() {
		session, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(out...)
	return out, nil
}

// How many sessions the filter matches that a rule spares: those a live process runs and those pinned
func (s *store) spared(ctx context.Context, q querier, f *sessionsv1.Filter, keys []string) (int32, int32, error) {
	count := func(change func(f *sessionsv1.Filter)) (int32, error) {
		copied := cloneFilter(f)
		change(copied)
		where, args := s.selection(copied, keys)
		var n int32
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s`+whereSQL(where), args...).Scan(&n)
		return n, err
	}
	total, err := count(func(*sessionsv1.Filter) {})
	if err != nil {
		return 0, 0, err
	}
	var owned, pinned int32
	if !f.GetIncludeOwned() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludeOwned = true })
		if err != nil {
			return 0, 0, err
		}
		owned = all - total
	}
	if !f.GetIncludePinned() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludePinned = true })
		if err != nil {
			return 0, 0, err
		}
		pinned = all - total
	}
	return owned, pinned, nil
}

func cloneFilter(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f == nil {
		return &sessionsv1.Filter{}
	}
	copied := *f
	return &copied
}

// The sessions the filter selects and what the rules spare, read once
func (s *store) selected(ctx context.Context, f *sessionsv1.Filter, keys []string) ([]*sessionsv1.Session, int32, int32, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	defer done()
	owned, pinned, err := s.spared(ctx, db, f, keys)
	if err != nil {
		return nil, 0, 0, err
	}
	where, args := s.selection(f, keys)
	list, err := s.candidates(ctx, db, where, args)
	return list, owned, pinned, err
}

func (s *store) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	f, dryRun := request.GetFilter(), request.GetDryRun()
	if f.GetIncludeOwned() {
		return nil, errors.New("Deleting never takes a session a terminal or the server runs now. Archive it instead.")
	}
	keys := s.living()
	out := &sessionsv1.PruneResponse{}
	var err error
	if out.Sessions, out.Owned, out.Pinned, err = s.selected(ctx, f, keys); err != nil {
		return nil, err
	}
	if dryRun || len(out.GetSessions()) == 0 {
		return out, nil
	}
	var removed []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		where, args := s.selection(f, keys)
		rows, err := tx.QueryContext(ctx, `SELECT s.id FROM sessions s`+whereSQL(where), args...)
		if err != nil {
			return err
		}
		tips, err := collect(rows)
		if err != nil {
			return err
		}
		// A conversation goes whole or stays whole: one with a session another process took up since it was read stays
		removed = nil
		for _, tip := range tips {
			chain, err := lineage(ctx, tx, tip)
			if err != nil {
				return err
			}
			taken := false
			for _, id := range chain {
				if err := s.check(ctx, tx, id, false); err != nil {
					if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
						taken = true
						break
					}
					return err
				}
			}
			if !taken {
				removed = append(removed, chain...)
			}
		}
		return deleteRows(ctx, tx, removed)
	})
	if err != nil {
		return nil, err
	}
	out.Deleted = int32(len(removed))
	s.changed(removed...)
	s.deleted(ctx, out.GetSessions(), removed, "prune", "")
	return out, nil
}

func (s *store) Archive(ctx context.Context, f *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error) {
	f = cloneFilter(f)
	f.IncludeArchived, f.IncludePinned = false, false
	out := &sessionsv1.ArchiveResponse{}
	var err error
	if out.Sessions, out.Owned, out.Pinned, err = s.selected(ctx, f, s.living()); err != nil {
		return nil, err
	}
	if dryRun {
		return out, nil
	}
	var ids []string
	for _, session := range out.GetSessions() {
		if err := s.archive(ctx, session.GetId(), false); err != nil {
			// A session another process took up since it was read stays, as the prune leaves it
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				continue
			}
			s.deleted(ctx, out.GetSessions(), ids, "archive", "")
			return nil, err
		}
		ids = append(ids, session.GetId())
	}
	out.Archived = int32(len(ids))
	s.deleted(ctx, out.GetSessions(), ids, "archive", "")
	return out, nil
}

// Archives the session with its whole conversation, marked as done by the idle sweep when automatic
func (s *store) archive(ctx context.Context, id string, automatic bool) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		chain, err := lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		// Every part of the conversation is checked: its newest one may run in another live process while an older one was selected
		for _, member := range chain {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET archived = 1, auto_archived = ? WHERE id IN (`+marks(len(chain))+`)`,
			append([]any{boolInt(automatic)}, strings2any(chain)...)...)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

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

// How many sessions and messages the store keeps of the profile, of every profile for none, and where they came from, with the size of its
// files
func (s *store) counted(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	out := &sessionsv1.StatsResponse{Path: s.path, JournalMode: s.mode, Profile: profile}
	// Every profile's sessions for none
	of, args := "", []any{}
	if profile != "" {
		of, args = " WHERE profile = ?", []any{profile}
	}
	// The messages every session stores as its triggers count them, which the messages themselves need not be read for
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
	for _, file := range []string{s.path, s.path + "-wal", s.path + "-shm"} {
		if info, err := os.Stat(file); err == nil {
			out.Bytes += info.Size()
		}
	}
	return out, nil
}

// Cleanup a long-lived server runs as it starts: mending the search index, archiving idle sessions, deleting old ones and compacting the
// file, each when its setting asks and its spacing allows
func (s *store) Start(ctx context.Context) {
	s.mu.Lock()
	s.background = ctx
	s.mu.Unlock()
	go s.mend(ctx)
	go func() {
		if err := s.housekeeping(ctx); err != nil {
			log.Warn().Err(err).Msg("Session database housekeeping failed")
		}
		s.notice(ctx)
	}()
}

func (s *store) housekeeping(ctx context.Context) error {
	file, err := s.file()
	if err != nil {
		return err
	}
	interval := s.config.GetDuration(sessionsconfig.MinIntervalHours)
	// One process at a time tidies the store, the others leaving it to that one
	return sqlitex.Locked(file+".maintenance.lock", 0, func(locked bool) error {
		if !locked {
			return nil
		}
		if s.config.GetBool(sessionsconfig.AutoArchive) {
			if err := s.autoArchive(ctx, s.config.GetDuration(sessionsconfig.AutoArchiveDays), interval); err != nil {
				log.Warn().Err(err).Msg("Session auto-archive failed")
			}
		}
		if !s.config.GetBool(sessionsconfig.AutoPrune) {
			return nil
		}
		// How long a session sits unused before it is deleted, the default for a length under 0
		return s.autoPrune(ctx, s.config.GetDuration(sessionsconfig.RetentionDays), interval)
	})
}

// A stored time of the database, false when it was never set
func (s *store) stamped(ctx context.Context, key string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return meta(ctx, db, key)
}

// Archives sessions idle for the length given, once per interval. A session a live process runs is never archived by itself
func (s *store) autoArchive(ctx context.Context, idle, interval time.Duration) error {
	at := now()
	if last, ok, err := s.stamped(ctx, "last_auto_archive"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	if idle < 0 {
		return nil
	}
	keys := s.living()
	where := []string{`s.archived = 0 AND NOT ` + continuedSQL("s") + ` AND s.pinned = 0 AND NOT (s.hidden <> 0 AND COALESCE(s.title, '') = ?)
		AND COALESCE(s.last_activity_at, s.started_at) < ?`}
	args := []any{sessions.BotChat, at - idle.Seconds()}
	if len(keys) > 0 {
		where = append(where, "s.owner NOT IN ("+marks(len(keys))+")")
		args = append(args, strings2any(keys)...)
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	stale, err := s.candidates(ctx, db, where, args)
	done()
	if err != nil {
		return err
	}
	var ids []string
	for _, session := range stale {
		if err := s.archive(ctx, session.GetId(), true); err != nil {
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				continue
			}
			s.deleted(ctx, stale, ids, "archive", "")
			return err
		}
		ids = append(ids, session.GetId())
	}
	s.deleted(ctx, stale, ids, "archive", "")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		return setMeta(ctx, tx, "last_auto_archive", strconv.FormatFloat(at, 'f', -1, 64))
	}); err != nil {
		return err
	}
	if len(ids) > 0 {
		log.Info().Int("sessions", len(ids)).Dur("idle", idle).Msg("Session auto-archive archived idle sessions")
	}
	return nil
}

// Deletes sessions inactive past the keep time and compacts the file when enough of it is free, once per interval
func (s *store) autoPrune(ctx context.Context, keep, interval time.Duration) error {
	at := now()
	if last, ok, err := s.stamped(ctx, "last_auto_prune"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	// Pruning and compacting rewrite the file, so they wait for the wall as On battery says of indexing. Nothing once icebath stops
	if power.Wait(ctx, s.config, power.Indexing, "Tidying the session database") != nil {
		return nil
	}
	cutoff := fromSeconds(at - keep.Seconds())
	result, err := s.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(cutoff)}})
	if err != nil {
		return err
	}
	vacuumed := false
	last, ok, err := s.stamped(ctx, "last_vacuum")
	if err != nil {
		return err
	}
	since, valid := elapsed(at, last, ok)
	due := !valid || since >= s.config.GetDuration(sessionsconfig.MinVacuumIntervalDays).Seconds()
	if s.config.GetBool(sessionsconfig.VacuumAfterPrune) && result.GetDeleted() > 0 && due {
		ratio, known := s.freelist(ctx)
		switch holders := foreignHolders(s.path); {
		case len(holders) > 0:
			log.Debug().Int("holders", len(holders)).Msg("Session auto-maintenance: skipping VACUUM while other processes hold the store")
		case !known || ratio > vacuumFreelist:
			if err := s.vacuum(ctx); err != nil {
				log.Warn().Err(err).Msg("Session database VACUUM failed")
			} else {
				vacuumed = true
				if err := s.write(ctx, func(tx *sql.Tx) error { return setMeta(ctx, tx, "last_vacuum", strconv.FormatFloat(at, 'f', -1, 64)) }); err != nil {
					log.Warn().Err(err).Msg("Session database VACUUM failed")
				}
			}
		default:
			log.Debug().Msgf("Session auto-maintenance: skipping VACUUM, only %.1f%% of pages reclaimable (threshold %.0f%%)", ratio*100,
				vacuumFreelist*100)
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

// Seconds since a stored time, false when unset or unreadable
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

// Share of the file's pages that are free, false when it can't be read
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

// Merges the search indexes and rewrites the file, the write-ahead log checkpointed before and truncated after
func (s *store) vacuum(ctx context.Context) error {
	if err := s.health(); err != nil {
		return err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return err
	}
	defer done()
	s.optimizeIndexes(ctx, db)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("WAL checkpoint (PASSIVE) before VACUUM failed")
	}
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		log.Debug().Err(err).Msg("WAL checkpoint (TRUNCATE) after VACUUM failed")
	}
	s.mu.Lock()
	if info, err := os.Stat(s.path); err == nil {
		s.dev, s.ino = identity(s.path, info)
	}
	s.mu.Unlock()
	return nil
}

// Merges each search index into one segment, returning how many were merged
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

// Tells the user a search index rebuild of a large database was left unfinished, when the notice is on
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
	if _, _, running, err := progressOf(ctx, db, wordBackfill); err == nil && running {
		log.Warn().Msg("The last rebuild of the session search index was cut short. Search still works. Run Rebuild search in /storage " +
			"again to finish it.")
	}
}
