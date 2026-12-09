package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// botChatKept is the condition over alias s that keeps the Bot Session out of an archive by filter, by its title alone, since a summary
// moves the title onto the newest session: an archive on purpose releases the title, which only the archive of that one session may do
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
	// hidden has every session that the archive hid, by the profile that each one was on as it was hidden
	hidden := map[string][]string{}
	var kept []*sessionsv1.Session
	for _, session := range out.GetSessions() {
		chain, err := s.archive(ctx, session.GetId(), false)
		if err != nil {
			// A session that another process took up after the read stays, the way a prune leaves it, and a conversation pinned since the
			// read stays and counts as pinned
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

// gather adds the sessions in more to hidden, both by profile
func gather(hidden, more map[string][]string) {
	for profile, ids := range more {
		hidden[profile] = append(hidden[profile], ids...)
	}
}

// errArchivePinned is the refusal of an archive of a listed session whose conversation was pinned after the listing, which the archive
// leaves as it is
var errArchivePinned = errors.New("The conversation was pinned after it was listed, so it was not archived.")

// archive sets the archived flag on the session and on every other session in its conversation, and returns the conversation by the
// profile that each session is on, read in the transaction that hides them. A conversation that holds a pinned session refuses with
// errArchivePinned, because both callers archive what a listing without pinned conversations showed. A deliberate archive clears the
// record that the idle sweep archived them. With automatic set, the idle sweep records that it archived the sessions it hides, and a
// session that was archived before keeps the record it has, so a deliberate archive never reads as the sweep's
func (s *store) archive(ctx context.Context, id string, automatic bool) (map[string][]string, error) {
	var hidden map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		hidden = nil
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
		chain, err := lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		// The check covers every part of the conversation, because another live process may run a newer part than the selected part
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
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET archived = 1, auto_archived = `+provenance+` WHERE id IN (`+marks(len(chain))+`)`,
			strings2any(chain)...)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return hidden, nil
}

// autoArchive archives sessions idle for longer than the given length, once per interval. The idle sweep never archives a session that a
// live process runs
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
	where := []string{`s.archived = 0 AND NOT ` + continuedSQL("s") + ` AND ` + unpinnedSQL("s") + ` AND NOT (s.hidden <> 0 AND
		COALESCE(s.title, '') = ?) AND ` + lastActive("s") + ` < ?`}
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
	archived := 0
	// The idle sweep tells no session hook, since a conversation it archived comes back when it is taken up again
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
