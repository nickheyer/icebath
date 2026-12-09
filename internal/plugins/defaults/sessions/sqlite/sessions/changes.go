package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (s *store) Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error) {
	if mark.GetRead() && mark.GetUnread() {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "unread", "a request can't mark a session read and unread at once")
	}
	id := mark.GetId()
	// scope is the conversation the marks applied to, and hidden has it by profile when the marks archived a conversation that was not
	// archived, so the session hooks hear of the archive as they hear of the archive by filter
	var scope []string
	var hidden map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		scope, hidden = nil, nil
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Marks apply to the whole conversation, so a session looks the same whichever part of it a list shows. The store checks each
		// part because another live process may run the conversation tip while a list shows an older part.
		var err error
		if scope, err = lineage(ctx, tx, id); err != nil {
			return err
		}
		for _, member := range scope {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		set := func(assignments string, args ...any) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET `+assignments+` WHERE id IN (`+marks(len(scope))+`)`, append(args, strings2any(scope)...)...)
			return err
		}
		if mark.Pinned != nil {
			if err := set(`pinned = ?`, boolInt(mark.GetPinned())); err != nil {
				return err
			}
			// Pinning brings a hidden session back into the lists, save a Bot Session, which stays hidden
			var botChat bool
			if err := tx.QueryRowContext(ctx, `SELECT hidden <> 0 AND COALESCE(title, '') = ? FROM sessions WHERE id = ?`, sessions.BotChat, id).Scan(&botChat); err != nil {
				return err
			}
			if mark.GetPinned() && !botChat && mark.Hidden == nil {
				if err := set(`hidden = 0`); err != nil {
					return err
				}
			}
		}
		if mark.Archived != nil {
			// Only a session that was not archived makes the archive a real one, which the session hooks hear of
			var was int
			if err := tx.QueryRowContext(ctx, `SELECT archived FROM sessions WHERE id = ?`, id).Scan(&was); err != nil {
				return err
			}
			if err := set(`archived = ?, auto_archived = 0`, boolInt(mark.GetArchived())); err != nil {
				return err
			}
			// A deliberate archive retires the Bot Session title, so the conversation is an ordinary archived one, shown among the archived
			// sessions, and the bot makes a fresh Bot Session at its next message
			if mark.GetArchived() {
				if _, err := retireBotChat(ctx, tx, id); err != nil {
					return err
				}
				if was == 0 {
					if hidden, err = profilesOf(ctx, tx, scope); err != nil {
						return err
					}
				}
			}
		}
		if mark.Hidden != nil {
			if err := set(`hidden = ?`, boolInt(mark.GetHidden())); err != nil {
				return err
			}
		}
		if mark.GetRead() {
			if err := set(`last_read_at = ?`, now()); err != nil {
				return err
			}
		}
		// The read watermark 0 lies before every activity, so the conversation reads as unread. NULL is a watermark never set, which reads
		// as read
		if mark.GetUnread() {
			if err := set(`last_read_at = 0`); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Every part of the conversation changed, so a watcher that shows any part of it hears of the marks
	s.changed(append([]string{id}, slices.DeleteFunc(scope, func(member string) bool { return member == id })...)...)
	s.deleted(ctx, hidden, "archive", "")
	return s.Get(ctx, id)
}

func (s *store) Update(ctx context.Context, id string, change sessions.Change) error {
	// A change of the model or of the billing route replaces what the first accounted call sets, so the usage deltas queued before it land
	// first. A drain that runs out of time lets the change go on
	if change.Model != nil || change.Provider != nil || change.BaseURL != nil {
		s.FlushUsage(ctx, sessions.UsageFlushWait)
	}
	var sets []string
	var args []any
	set := func(column string, value *string) {
		if value != nil {
			sets = append(sets, column+" = NULLIF(?, '')")
			args = append(args, *value)
		}
	}
	set("model", change.Model)
	set("billing_provider", change.Provider)
	set("billing_base_url", change.BaseURL)
	set("cwd", change.Directory)
	set("git_branch", change.GitBranch)
	set("git_repo_root", change.GitRoot)
	if change.Surface != nil && strings.TrimSpace(*change.Surface) != "" {
		sets = append(sets, "surface = ?")
		args = append(args, surfaceName(*change.Surface))
	}
	// These columns keep an empty value unchanged, because none of them is ever unknown
	plain := func(column string, value *string) {
		if value != nil {
			sets = append(sets, column+" = ?")
			args = append(args, *value)
		}
	}
	plain("account", change.Account)
	plain("effort", change.Effort)
	plain("speed", change.Speed)
	plain("route_from", change.RouteFrom)
	if change.Yolo != nil {
		sets = append(sets, "yolo = ?")
		args = append(args, boolInt(*change.Yolo))
	}
	if peer := change.Peer; peer != nil {
		sets = append(sets, "user_id = COALESCE(NULLIF(?, ''), user_id)", "session_key = COALESCE(NULLIF(?, ''), session_key)",
			"chat_id = COALESCE(NULLIF(?, ''), chat_id)", "chat_type = COALESCE(NULLIF(?, ''), chat_type)", "thread_id = COALESCE(NULLIF(?, ''), thread_id)",
			"display_name = COALESCE(NULLIF(?, ''), display_name)", "origin_json = COALESCE(NULLIF(?, ''), origin_json)")
		args = append(args, peer.GetUserId(), peer.GetSessionKey(), peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(),
			peer.GetOrigin())
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if len(sets) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...); err != nil {
				return err
			}
		}
		// An activity in the change follows the rules of Touch and ClearActivity: a text is stamped at the current time with the unknown
		// provenance, and an empty text clears the activity and keeps its time
		if change.Activity != nil {
			var err error
			if *change.Activity == "" {
				_, err = clearActivity(ctx, tx, id)
			} else {
				_, err = touchActivity(ctx, tx, id, now(), *change.Activity, sessions.ProvenanceUnknown)
			}
			if err != nil {
				return err
			}
		}
		if len(change.ModelConfig) == 0 {
			return nil
		}
		return mergeConfig(ctx, tx, id, change.ModelConfig)
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// mergeConfig merges patch into the session model settings in the transaction, each key as setSetting stores it: a nil value removes its
// key and every other value is kept as its JSON. The keys the patch leaves alone keep their written form, and a session the store does not
// have is sessions.ErrNotFound. A change of the store's own Update and the receipt operations session.sidecars and session.create share it
func mergeConfig(ctx context.Context, tx *sql.Tx, id string, patch map[string]any) error {
	return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
		for _, key := range slices.Sorted(maps.Keys(patch)) {
			if err := setSetting(merged, key, patch[key]); err != nil {
				return err
			}
		}
		return nil
	})
}

// activityPatience is how long an activity stamp or clear retries a store that another writer holds. A stamp only observes what a session
// does, so it gives up much sooner than other writes and never holds up the turn that makes it
const activityPatience = 500 * time.Millisecond

func (s *store) Touch(ctx context.Context, id string, at time.Time, description, provenance string) error {
	if id == "" {
		return nil
	}
	when := now()
	if !at.IsZero() {
		// Unix seconds from the whole seconds and the nanoseconds apart, which never overflow for a time far from now
		if when = float64(at.Unix()) + float64(at.Nanosecond())/1e9; !sessions.Trusted(when) {
			return fault.Refuse(fault.ReasonInvalidParams, "at", "The activity time lies outside the range of times the store keeps.")
		}
	}
	landed := false
	err := s.writeWithin(ctx, activityPatience, func(tx *sql.Tx) error {
		var err error
		landed, err = touchActivity(ctx, tx, id, when, description, provenance)
		return err
	})
	if err == nil && landed {
		s.changed(id)
	}
	return err
}

func (s *store) ClearActivity(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	// A clear runs where a turn ends, so a session whose activity is clear already costs one read and no write. When the read fails, the
	// write decides
	if db, done, err := s.read(ctx); err == nil {
		already, err := clearAlready(ctx, db, id)
		done()
		if err == nil && already {
			return nil
		}
	}
	cleared := false
	err := s.writeWithin(ctx, activityPatience, func(tx *sql.Tx) error {
		var err error
		cleared, err = clearActivity(ctx, tx, id)
		return err
	})
	if err == nil && cleared {
		s.changed(id)
	}
	return err
}

// touchActivity stamps the session activity at when, in Unix seconds: the description as sessions.BoundActivity gives it and the
// provenance as sessions.NormalizeProvenance gives it, all three in one statement, and only when when is later than the last activity of
// the session or the session has none. It reports whether the stamp landed. A session that does not exist takes no stamp and gives no
// error
func touchActivity(ctx context.Context, q querier, id string, when float64, description, provenance string) (bool, error) {
	result, err := q.ExecContext(ctx, `UPDATE sessions SET last_activity_at = ?, last_activity_description = ?, last_activity_provenance = ?
		WHERE id = ? AND (last_activity_at IS NULL OR last_activity_at < ?)`,
		when, sessions.BoundActivity(description), sessions.NormalizeProvenance(provenance), id, when)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// clearActivity empties the session activity description and sets its provenance to unknown, keeping the last activity time. It reports
// whether it changed the session: a session whose activity is clear already, and a session that does not exist, stay as they are
func clearActivity(ctx context.Context, q querier, id string) (bool, error) {
	result, err := q.ExecContext(ctx, `UPDATE sessions SET last_activity_description = '', last_activity_provenance = ?1
		WHERE id = ?2 AND (COALESCE(last_activity_description, '') <> '' OR COALESCE(last_activity_provenance, '') NOT IN ('', ?1))`,
		sessions.ProvenanceUnknown, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// clearAlready reports whether the session activity is clear: no description, and no provenance or the unknown one. A session that does
// not exist counts as clear, since there is nothing to clear
func clearAlready(ctx context.Context, q querier, id string) (bool, error) {
	var already bool
	err := q.QueryRowContext(ctx, `SELECT COALESCE(last_activity_description, '') = '' AND COALESCE(last_activity_provenance, '') IN ('', ?1)
		FROM sessions WHERE id = ?2`, sessions.ProvenanceUnknown, id).Scan(&already)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return already, err
}

// reconfigure rewrites the session model settings in the transaction with the edit. Every key that the edit leaves alone keeps its written
// form, and settings that hold no JSON object, a JSON null among them, start over from an empty object.
func reconfigure(ctx context.Context, tx *sql.Tx, id string, edit func(merged map[string]json.RawMessage) error) error {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT model_config FROM sessions WHERE id = ?`, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	} else if err != nil {
		return err
	}
	merged := settingsOf(raw)
	if err := edit(merged); err != nil {
		return err
	}
	var text any
	if len(merged) > 0 {
		data, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		text = string(data)
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET model_config = ? WHERE id = ?`, text, id)
	return err
}

func (s *store) Configure(ctx context.Context, id string, values map[string]any, bare *bool, fixed bool) (*sessions.Overrides, error) {
	var stored *sessions.Overrides
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			current := &sessions.Overrides{}
			if kept, ok := merged[sessions.OverridesKey]; ok {
				if err := json.Unmarshal(kept, current); err != nil {
					current = &sessions.Overrides{}
				}
			}
			next := current.Merge(nil, bare)
			if fixed {
				next = next.Fix(values)
			} else {
				next = next.Merge(values, nil)
			}
			data, err := json.Marshal(next)
			if err != nil {
				return err
			}
			merged[sessions.OverridesKey] = data
			stored = next
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return stored, nil
}

// Move moves the whole conversation and every subagent conversation below it to the profile. A title that the profile already uses gets
// the next free number in its lineage there. The chat keys of the moved sessions, the routes that lead into them and the records that
// name those routes move into the chat namespace of the profile in the same write, so no chat of a profile they left routes into them,
// and each parent link that the move leaves between two profiles is detached (rehome, severCrossed). A move to the profile the sessions
// are on already keeps them there and brings into its namespace a chat key or a route of another profile that leads into them. Once the
// move commits, the files and folders that the moved sessions keep beside the store follow them from the profile that each session left.
// A write of one of those files waits for the move, so it lands on the profile that has the session.
func (s *store) Move(ctx context.Context, id, profile string) error {
	// The files beside the store stay still from before the profile changes until they followed the moved sessions
	defer s.registry.Moving()()
	var touched []string
	// left has the moved sessions by the profile that each one was on before the move
	var left map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		moved, gone, err := s.moveFamily(ctx, tx, id, profile)
		if err != nil {
			return err
		}
		cut, err := s.severCrossed(ctx, tx, moved)
		if err != nil {
			return err
		}
		touched, left = touchedBy(moved, cut), gone
		return nil
	})
	if err == nil {
		s.carried(map[string]map[string][]string{profile: left}, touched)
	}
	return err
}

// moveFamily moves the session, its whole conversation and every subagent conversation below it to the profile in the caller's write, and
// returns the moved sessions and, by the profile that each one was on before, those whose profile changed. A title that the profile
// already uses gets the next free number in its lineage there, and what names the moved sessions follows them into the chat namespace of
// the profile (rehome). A session another live process runs refuses the move, and a session the store does not have is
// sessions.ErrNotFound
func (s *store) moveFamily(ctx context.Context, tx *sql.Tx, id, profile string) ([]string, map[string][]string, error) {
	if _, err := get(ctx, tx, id); err != nil {
		return nil, nil, err
	}
	moved, err := family(ctx, tx, []string{id})
	if err != nil {
		return nil, nil, err
	}
	left := map[string][]string{}
	for _, member := range moved {
		if err := s.check(ctx, tx, member, false); err != nil {
			return nil, nil, err
		}
		var title sql.NullString
		var was string
		if err := tx.QueryRowContext(ctx, `SELECT title, profile FROM sessions WHERE id = ?`, member).Scan(&title, &was); err != nil {
			return nil, nil, err
		}
		if was != profile {
			left[was] = append(left[was], member)
		}
		if title.Valid {
			var taken int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE profile = ? AND title = ? AND id <> ?`, profile, title.String, member).Scan(&taken)
			switch {
			case err == nil:
				next, err := nextTitle(ctx, tx, profile, title.String)
				if err != nil {
					return nil, nil, err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ?`, next, member); err != nil {
					return nil, nil, err
				}
			case !errors.Is(err, sql.ErrNoRows):
				return nil, nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET profile = ? WHERE id = ?`, profile, member); err != nil {
			return nil, nil, err
		}
	}
	if err := rehome(ctx, tx, moved, profile); err != nil {
		return nil, nil, err
	}
	return moved, left, nil
}

// change runs one statement that must change the session and is refused while another live process runs the session. When the statement
// changes zero rows, the session counts as not found.
func (s *store) change(ctx context.Context, id, query string, args ...any) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return sessions.ErrNotFound
		}
		return nil
	})
	if err == nil {
		s.changed(id)
	}
	return err
}
