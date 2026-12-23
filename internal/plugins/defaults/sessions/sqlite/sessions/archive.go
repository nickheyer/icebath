package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// botChatKept excludes the Bot Session from filtered archiving by title. Compaction moves that title to the newest session, so
// only explicit single-session archive releases it.
const botChatKept = `COALESCE(s.title, '') <> '` + sessions.BotChat + `'`

func (s *store) Archive(ctx context.Context, f *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error) {
	f = cloneFilter(f)
	f.IncludeArchived, f.IncludePinned = false, false
	out := &sessionsv1.ArchiveResponse{}
	var err error
	if out.Sessions, out.Owned, out.Pinned, err = s.selected(ctx, f, s.living(), botChatKept); err != nil {
		return nil, err
	}
	if dryRun {
		return out, nil
	}
	archived := 0
	// hidden maps profile name to newly hidden session IDs for deletion notifications.
	hidden := map[string][]string{}
	var kept []*sessionsv1.Session
	for _, session := range out.GetSessions() {
		chain, err := s.archive(ctx, session.GetId(), false)
		if err != nil {
			// Skip sessions acquired by another process or pinned since listing.
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				continue
			}
			if errors.Is(err, errArchivePinned) {
				out.Pinned++
				continue
			}
			s.deleted(ctx, hidden, "archive", "")
			return nil, err
		}
		gather(hidden, chain)
		kept = append(kept, session)
		archived++
	}
	out.Sessions = kept
	out.Archived = int32(archived)
	s.deleted(ctx, hidden, "archive", "")
	return out, nil
}

// gather appends the session IDs in more into hidden by profile.
func gather(hidden, more map[string][]string) {
	for profile, ids := range more {
		hidden[profile] = append(hidden[profile], ids...)
	}
}

// errArchivePinned is returned when a session in the conversation was pinned after listing.
var errArchivePinned = errors.New("Conversation was pinned after listing, so it was not archived.")

// archive marks the session and its lineage as archived and returns hidden session IDs grouped by profile.
// It fails with errArchivePinned if any member is pinned. When automatic is true, previously unarchived sessions
// are marked auto_archived while existing auto_archived flags are preserved.
func (s *store) archive(ctx context.Context, id string, automatic bool) (map[string][]string, error) {
	var hidden map[string][]string
	var chain []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		hidden, chain = nil, nil
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions s WHERE s.id = ? AND `+unpinnedSQL("s"), id).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return errArchivePinned
		case err != nil:
			return err
		}
		var err error
		chain, err = lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		// Check ownership across the full lineage because another process may hold a newer segment.
		for _, member := range chain {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		if hidden, err = profilesOf(ctx, tx, chain); err != nil {
			return err
		}
		provenance := `0`
		if automatic {
			provenance = `CASE WHEN archived = 0 THEN 1 ELSE auto_archived END`
		}
		for _, batch := range chunks(chain) {
			if _, err = tx.ExecContext(ctx, `UPDATE sessions SET archived = 1, auto_archived = `+provenance+` WHERE id IN (`+marks(len(batch))+`)`,
				strings2any(batch)...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(chain...)
	return hidden, nil
}

// autoArchive archives sessions idle longer than idle once per interval, skipping live-owned sessions.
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
	launch.StartupOf(ctx).Lease(upkeepLease, "sessions_auto_archive")
	keys := s.living()
	// Exclude spend ledgers from auto-archiving so they do not appear alongside chats or get pruned with them.
	where := []string{`s.archived = 0 AND NOT ` + continuedSQL("s") + ` AND ` + unpinnedSQL("s") + ` AND NOT (s.hidden <> 0 AND
		(COALESCE(s.title, '') = ? OR COALESCE(s.end_reason, '') IN (?, ?))) AND ` + lastActive("s") + ` < ?`}
	args := []any{sessions.BotChat, sessions.LedgerCurator, sessions.LedgerReview, at - idle.Seconds()}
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
	archived := 0
	// Auto-archive skips session deletion hooks because conversations are restored when resumed.
	for _, session := range stale {
		if _, err := s.archive(ctx, session.GetId(), true); err != nil {
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere || errors.Is(err, errArchivePinned) {
				continue
			}
			return err
		}
		archived++
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		return setMeta(ctx, tx, "last_auto_archive", strconv.FormatFloat(at, 'f', -1, 64))
	}); err != nil {
		return err
	}
	if archived > 0 {
		log.Info().Int("sessions", archived).Dur("idle", idle).Msg("Session auto-archive archived idle sessions")
	}
	return nil
}
