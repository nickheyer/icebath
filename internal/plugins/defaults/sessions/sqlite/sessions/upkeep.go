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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Share of pages a database must have free before automatic cleanup compacts it
const vacuumFreelist = 0.25

// Sources whose sessions left open are ended by automatic cleanup once older than the keep time
var staleOpenSources = []string{"cli", "tui", "cron", "kanban", "acp", "api_server", "subagent", "tool", "recovered"}

// Sources whose sessions a process that died left open are closed when the server starts
var orphanSources = []string{"tui", "subagent", "unknown"}

// Sessions open in the pinned head of a compression chain, which its pin covers too, over aliases c and p
const pinnedTail = `WITH RECURSIVE tail(id) AS (
	SELECT c.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id WHERE p.pinned = 1 AND ` + continuation + `
	UNION SELECT c.id FROM tail JOIN sessions p ON p.id = tail.id JOIN sessions c ON c.parent_session_id = p.id WHERE ` + continuation + `
) SELECT id FROM tail`

// Selection of a prune or archive over alias s: ended sessions unless open ones are asked for, archived ones only when asked, pinned ones
// never unless asked, the conditions of the filter
func (s *store) selection(f *sessionsv1.Filter, archive bool) ([]string, []any) {
	where, args := s.where(f, true)
	if !f.GetIncludeOpen() {
		where = append(where, "s.ended_at IS NOT NULL")
	}
	if !f.GetIncludeArchived() {
		where = append(where, "s.archived = 0")
	}
	if !f.GetIncludePinned() {
		where = append(where, "s.pinned = 0 AND s.id NOT IN ("+pinnedTail+")")
	}
	if archive {
		where = append(where, "COALESCE(s.end_reason, '') <> 'compression'")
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
	return out, rows.Err()
}

// How many sessions the filter matches that a rule spares: those still open and those pinned
func (s *store) spared(ctx context.Context, q querier, f *sessionsv1.Filter, archive bool) (int32, int32, error) {
	count := func(change func(f *sessionsv1.Filter)) (int32, error) {
		copied := cloneFilter(f)
		change(copied)
		where, args := s.selection(copied, archive)
		var n int32
		err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s`+whereSQL(where), args...).Scan(&n)
		return n, err
	}
	total, err := count(func(*sessionsv1.Filter) {})
	if err != nil {
		return 0, 0, err
	}
	var open, pinned int32
	if !f.GetIncludeOpen() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludeOpen = true })
		if err != nil {
			return 0, 0, err
		}
		open = all - total
	}
	if !f.GetIncludePinned() {
		all, err := count(func(f *sessionsv1.Filter) { f.IncludePinned = true })
		if err != nil {
			return 0, 0, err
		}
		pinned = all - total
	}
	return open, pinned, nil
}

func cloneFilter(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f == nil {
		return &sessionsv1.Filter{}
	}
	copied := *f
	return &copied
}

func (s *store) Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	f, dryRun := request.GetFilter(), request.GetDryRun()
	if f.GetIncludeOpen() {
		return nil, errors.New("Deleting never takes sessions that are still open. Archive them instead.")
	}
	db, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	out := &sessionsv1.PruneResponse{}
	if out.Open, out.Pinned, err = s.spared(ctx, db, f, false); err != nil {
		return nil, err
	}
	where, args := s.selection(f, false)
	// A chain is deleted whole or not at all: an ancestor a kept continuation still holds is kept
	where = append(where, "s.id NOT IN (WITH RECURSIVE kept(id) AS (SELECT p.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id WHERE "+
		continuation+" AND c.id NOT IN (SELECT s.id FROM sessions s"+whereSQL(where)+") UNION SELECT p.id FROM kept JOIN sessions c ON c.id = kept.id "+
		"JOIN sessions p ON p.id = c.parent_session_id WHERE "+continuation+") SELECT id FROM kept)")
	args = append(args, args...)
	if out.Sessions, err = s.candidates(ctx, db, where, args); err != nil {
		return nil, err
	}
	if dryRun || len(out.GetSessions()) == 0 {
		return out, nil
	}
	if refused := refusal("Deleting sessions", s.path, foreignHolders(s.path), request.GetForce()); refused != "" {
		return nil, &sessions.HeldError{Text: refused}
	}
	var removed []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT s.id FROM sessions s`+whereSQL(where), args...)
		if err != nil {
			return err
		}
		ids, err := collect(rows)
		if err != nil {
			return err
		}
		held, err := guarded(ctx, tx, ids)
		if err != nil {
			return err
		}
		removed = slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(held, id) })
		out.Busy = int32(len(held))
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
	db, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	f = cloneFilter(f)
	f.IncludeArchived, f.IncludePinned = false, false
	out := &sessionsv1.ArchiveResponse{}
	if out.Open, out.Pinned, err = s.spared(ctx, db, f, true); err != nil {
		return nil, err
	}
	where, args := s.selection(f, true)
	if out.Sessions, err = s.candidates(ctx, db, where, args); err != nil {
		return nil, err
	}
	if dryRun {
		return out, nil
	}
	var ids []string
	for _, session := range out.GetSessions() {
		if err := s.archive(ctx, session.GetId(), false); err != nil {
			s.deleted(ctx, out.GetSessions(), ids, "archive", "")
			return nil, err
		}
		ids = append(ids, session.GetId())
	}
	out.Archived = int32(len(ids))
	s.deleted(ctx, out.GetSessions(), ids, "archive", "")
	return out, nil
}

// Archives the session with its compression chain, marked as done by the idle sweep when automatic
func (s *store) archive(ctx context.Context, id string, automatic bool) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		chain, err := lineage(ctx, tx, id)
		if err != nil {
			return err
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
	db, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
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
	if out.Indexing, err = s.Indexing(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Cleanup a long-lived server runs as it starts: archiving idle sessions, deleting old ones and compacting the file, each when its setting
// asks and its spacing allows, then closing sessions a process that died left open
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
	grace, idle := s.config.GetDuration(sessionsconfig.OrphanReapGrace), s.config.GetDuration(sessionsconfig.OrphanSweepIdle)
	if !s.config.GetBool(sessionsconfig.StartupOrphanSweep) || grace <= 0 || idle <= 0 {
		return
	}
	time.AfterFunc(grace, func() {
		swept, err := s.SweepOrphans(ctx, orphanSources, idle)
		switch {
		case err != nil:
			log.Warn().Err(err).Msg("Orphaned session row sweep failed")
		case len(swept) > 0:
			log.Info().Msgf("Closed %s from a previous process (startup_orphan_reap): %s", strs.Count(len(swept), "orphaned session row"),
				strings.Join(swept, ", "))
		}
	})
}

func (s *store) housekeeping(ctx context.Context) error {
	interval := s.config.GetDuration(sessionsconfig.MinIntervalHours)
	if s.config.GetBool(sessionsconfig.AutoArchive) {
		if err := s.autoArchive(ctx, s.config.GetDuration(sessionsconfig.AutoArchiveDays), interval); err != nil {
			log.Warn().Err(err).Msg("Session auto-archive failed")
		}
	}
	if !s.config.GetBool(sessionsconfig.AutoPrune) {
		return nil
	}
	// How long a session sits unused before it is deleted, the default for a length under 0
	keep := s.config.GetDuration(sessionsconfig.RetentionDays)
	file, err := s.file()
	if err != nil {
		return err
	}
	return sqlitex.Locked(file+".maintenance.lock", 0, func(locked bool) error {
		if !locked {
			return nil
		}
		return s.autoPrune(ctx, keep, interval)
	})
}

// Archives sessions idle for the length given, once per interval
func (s *store) autoArchive(ctx context.Context, idle, interval time.Duration) error {
	db, err := s.read(ctx)
	if err != nil {
		return err
	}
	at := now()
	if last, ok, err := meta(ctx, db, "last_auto_archive"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	if idle < 0 {
		return nil
	}
	stale, err := s.candidates(ctx, db, []string{`s.archived = 0 AND COALESCE(s.end_reason, '') <> 'compression' AND s.pinned = 0 AND s.id NOT IN (` +
		pinnedTail + `) AND NOT (s.hidden <> 0 AND COALESCE(s.title, '') = ?) AND COALESCE(s.last_activity_at, s.started_at) < ?`},
		[]any{sessions.BotChat, at - idle.Seconds()})
	if err != nil {
		return err
	}
	var ids []string
	for _, session := range stale {
		if err := s.archive(ctx, session.GetId(), true); err != nil {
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

// Deletes sessions inactive past the keep time, ends stale open ones and compacts the file when enough of it is free, once per interval
func (s *store) autoPrune(ctx context.Context, keep, interval time.Duration) error {
	db, err := s.read(ctx)
	if err != nil {
		return err
	}
	at := now()
	if last, ok, err := meta(ctx, db, "last_auto_prune"); err != nil {
		return err
	} else if since, valid := elapsed(at, last, ok); valid && since < interval.Seconds() {
		return nil
	}
	// Pruning and compacting rewrite the file, so they wait for the wall as On battery says of indexing; nothing once icebath stops
	if power.Wait(ctx, s.config, power.Indexing, "Tidying the session database") != nil {
		return nil
	}
	cutoff := fromSeconds(at - keep.Seconds())
	result, err := s.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(cutoff)}, Force: true})
	if err != nil {
		return err
	}
	closed, err := s.SweepOrphans(ctx, staleOpenSources, keep)
	if err != nil {
		return err
	}
	vacuumed := false
	last, ok, err := meta(ctx, db, "last_vacuum")
	if err != nil {
		return err
	}
	since, valid := elapsed(at, last, ok)
	due := !valid || since >= s.config.GetDuration(sessionsconfig.MinVacuumIntervalDays).Seconds()
	if s.config.GetBool(sessionsconfig.VacuumAfterPrune) && result.GetDeleted() > 0 && due {
		ratio, known := s.freelist(ctx, db)
		switch holders := foreignHolders(s.path); {
		case len(holders) > 0:
			log.Debug().Msgf("Session auto-maintenance: skipping VACUUM, %s the store or a WAL sidecar",
				strs.Agreeing(len(holders), "other process", "holds", "hold"))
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
	if len(closed) > 0 || result.GetDeleted() > 0 {
		log.Info().Int("closed", len(closed)).Int32("pruned", result.GetDeleted()).Dur("inactive", keep).Bool("vacuumed", vacuumed).
			Msg("Session auto-maintenance closed stale open sessions and pruned inactive ones")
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
func (s *store) freelist(ctx context.Context, db *sql.DB) (float64, bool) {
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
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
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

// Tells the person a search index rebuild of a large database was left unfinished, when the notice is on
func (s *store) notice(ctx context.Context) {
	if s.config.GetString(sqliteconfig.FTSOptimizeNotice) == sqliteconfig.Off {
		return
	}
	db, err := s.read(ctx)
	if err != nil {
		return
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Size() < 512<<20 {
		return
	}
	if _, _, running, err := progressOf(ctx, db, wordBackfill); err == nil && running {
		log.Warn().Msg("The last rebuild of the session search index was cut short. Search still works. Run Rebuild search in /storage " +
			"again to finish it.")
	}
}
