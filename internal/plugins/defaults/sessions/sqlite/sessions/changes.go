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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func (s *store) Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error) {
	if mark.GetRead() && mark.GetUnread() {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "unread", "cannot mark a session read and unread in the same request")
	}
	id := mark.GetId()
	// scope holds the affected conversation lineage; hidden groups newly archived sessions by profile for delete hooks.
	var scope []string
	var hidden map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		scope, hidden = nil, nil
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Apply marks across the whole lineage and check ownership on each segment in case another process owns the tip.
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
			for _, batch := range chunks(scope) {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+assignments+` WHERE id IN (`+marks(len(batch))+`)`,
					append(slices.Clone(args), strings2any(batch)...)...); err != nil {
					return err
				}
			}
			return nil
		}
		if mark.Pinned != nil {
			if err := set(`pinned = ?`, boolInt(mark.GetPinned())); err != nil {
				return err
			}
			// Pinning unhides ordinary sessions while keeping Bot Sessions hidden.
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
			// Record newly archived sessions for delete hooks only when transitioning from unarchived.
			var was int
			if err := tx.QueryRowContext(ctx, `SELECT archived FROM sessions WHERE id = ?`, id).Scan(&was); err != nil {
				return err
			}
			if err := set(`archived = ?, auto_archived = 0`, boolInt(mark.GetArchived())); err != nil {
				return err
			}
			// Explicit archiving retires the Bot Session title so the next message starts a fresh Bot Session.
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
		// Mark unread with 0 (older than all activity); NULL means read (never set).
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
	// Notify watchers for every segment in the conversation.
	s.changed(append([]string{id}, slices.DeleteFunc(scope, func(member string) bool { return member == id })...)...)
	s.deleted(ctx, hidden, "archive", "")
	return s.Get(ctx, id)
}

func (s *store) Update(ctx context.Context, id string, change sessions.Change) error {
	// Flush queued usage deltas before changing model or billing route so prior usage accounts against previous settings.
	if change.Model != nil || change.Provider != nil || change.BaseURL != nil {
		s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
	}
	if change.ApprovalMode != nil {
		if err := approvalMode(*change.ApprovalMode); err != nil {
			return err
		}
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
	// Write empty string verbatim for fields where empty string is meaningful rather than SQL NULL.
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
	plain("approval_mode", change.ApprovalMode)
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

// mergeConfig patches model_config in place within tx: nil removes a key, non-nil overwrites it,
// and untouched keys stay intact (shared by Update, session.sidecars, and session.create).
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

// activityPatience bounds lock retries for activity timestamps/clears so observer updates never stall active turns.
const activityPatience = 500 * time.Millisecond

func (s *store) Touch(ctx context.Context, id string, at time.Time, description, provenance string) error {
	if id == "" {
		return nil
	}
	when := now()
	if !at.IsZero() {
		// Compute Unix seconds separately from nanoseconds to avoid int64 nanosecond overflow on extreme timestamps.
		if when = float64(at.Unix()) + float64(at.Nanosecond())/1e9; !sessions.Trusted(when) {
			return fault.Refuse(fault.ReasonInvalidParams, "at", "Activity timestamp is outside the trusted time range.")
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
	// Fast-path skip via read connection when activity is already clear; fall back to write transaction if the read fails.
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

// touchActivity updates last_activity_at, bounded description, and normalized provenance if when is newer than existing activity.
// Missing sessions are ignored without error.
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

// clearActivity clears activity description and sets provenance to unknown while preserving last_activity_at.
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

// clearAlready reports whether session activity is already clear (or the session does not exist).
func clearAlready(ctx context.Context, q querier, id string) (bool, error) {
	var already bool
	err := q.QueryRowContext(ctx, `SELECT COALESCE(last_activity_description, '') = '' AND COALESCE(last_activity_provenance, '') IN ('', ?1)
		FROM sessions WHERE id = ?2`, sessions.ProvenanceUnknown, id).Scan(&already)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return already, err
}

// reconfigure applies edit to the decoded model_config JSON object, resetting non-object JSON to {} and preserving untouched keys.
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
		err := reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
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
		if err != nil || fixed {
			return err
		}
		// A setting change is part of the session's revision fence, so a client holding an older revision is refused like after any other
		// edit. Capturing the profile baseline is bookkeeping of the owning turn and leaves the revision alone.
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return stored, nil
}

// Move transfers a conversation and all descendant subagent trees to profile, disambiguating colliding titles,
// rehoming chat keys and routes into profile's namespace, severing cross-profile parent links, and moving sidecar artifacts.
func (s *store) Move(ctx context.Context, id, profile string) error {
	// Hold artifact move lock until database move and sidecar file transfers finish.
	defer s.registry.Moving()()
	var touched []string
	// left groups moved session IDs by their previous profile.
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

// moveFamily moves the session, its lineage, and descendant subagent sessions to profile within tx,
// returning all moved IDs and a map of prior profile -> IDs that changed profile.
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
	}
	if err := s.requireIdle(ctx, tx, moved...); err != nil {
		return nil, nil, err
	}
	for _, member := range moved {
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

// change executes a single-session update under ownership checks, returning sessions.ErrNotFound if zero rows matched.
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
