package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// emptySession matches sessions without a title, messages, or child sessions.
const emptySession = `SELECT 1 FROM sessions s WHERE s.id = ? AND COALESCE(s.title, '') = ''
	AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND NOT EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = s.id)`

// Delete removes id, its local conversation, continuation chain, and descendant subagents if idle, retiring IDs and media.
func (s *store) Delete(ctx context.Context, id string) ([]string, error) {
	var removed, orphans []string
	// byProfile groups deleted session IDs by profile.
	var byProfile map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed, orphans, byProfile = nil, nil, nil
		if _, err := get(ctx, tx, id); err != nil {
			return err
		}
		targets, err := deleteTargets(ctx, tx, id, nil)
		if err != nil {
			return err
		}
		if orphans, byProfile, err = removing(ctx, tx, targets); err != nil {
			return err
		}
		if err := s.deleteWalked(ctx, tx, targets, s.rootOf(byProfile, id), false); err != nil {
			return err
		}
		removed = targets
		return nil
	})
	if err != nil {
		return nil, typed(err, id)
	}
	s.gone(ctx, removed, orphans, byProfile, id)
	return removed, nil
}

// DeleteChecked deletes id only if targets and transcript marks still match check.
func (s *store) DeleteChecked(ctx context.Context, id string, check sessions.DeleteCheck) ([]string, error) {
	var removed, orphans []string
	var byProfile map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed, orphans, byProfile = nil, nil, nil
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			// Missing sessions have no targets, so non-empty check.Targets indicates staleness.
			if len(check.Targets) > 0 {
				return nil
			}
			return sessions.ErrNotFound
		case err != nil:
			return err
		}
		targets, err := deleteTargets(ctx, tx, id, nil)
		if err != nil {
			return err
		}
		if check.Guarded {
			// Report the requested session ID rather than the specific leased member.
			for _, target := range targets {
				switch err := s.requireUnleased(ctx, tx, target); {
				case fault.GuardRefusal(err):
					return fault.WriteGuarded(id)
				case err != nil:
					return err
				}
			}
		}
		if len(check.Targets) > 0 && !sameIDs(check.Targets, targets) {
			return nil
		}
		for _, seen := range slices.Sorted(maps.Keys(check.Seen)) {
			mark, found, err := transcriptMark(ctx, tx, seen)
			if err != nil {
				return err
			}
			if !found || mark != check.Seen[seen] {
				return nil
			}
		}
		if orphans, byProfile, err = removing(ctx, tx, targets); err != nil {
			return err
		}
		if err := s.deleteWalked(ctx, tx, targets, s.rootOf(byProfile, id), false); err != nil {
			return err
		}
		removed = targets
		return nil
	})
	if err != nil {
		return nil, typed(err, id)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	s.gone(ctx, removed, orphans, byProfile, id)
	return removed, nil
}

// DeleteIfEmpty removes id if it is unowned, unleased, and has no title, messages, children, or conversation siblings.
// The retirement marker expires after the retry horizon so the ID can be reused.
func (s *store) DeleteIfEmpty(ctx context.Context, id string) ([]string, error) {
	var removed []string
	var byProfile map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed, byProfile = nil, nil
		// Skip sessions with an active lease or owned by another live process, even if no rows were written yet.
		switch err := s.requireUnleased(ctx, tx, id); {
		case fault.GuardRefusal(err):
			return nil
		case err != nil:
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				return nil
			}
			return err
		}
		// Keep sessions that remain part of a multi-member local conversation.
		members, _, err := localConversation(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(members) != 1 {
			return nil
		}
		var one int
		switch err := tx.QueryRowContext(ctx, emptySession, id).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if byProfile, err = profilesOf(ctx, tx, []string{id}); err != nil {
			return err
		}
		// Record an expiring retirement marker inside the write transaction.
		if err := retire(ctx, tx, []string{id}, map[string]bool{id: true}, s.rootOf(byProfile, id)); err != nil {
			return err
		}
		if err := deleteRows(ctx, tx, []string{id}); err != nil {
			return err
		}
		removed = []string{id}
		return nil
	})
	if err != nil {
		return nil, typed(err, id)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	s.gone(ctx, removed, nil, byProfile, id)
	return removed, nil
}

// deleteInTransaction deletes id and its delete targets inside tx under rule, returning removed IDs.
func (s *store) deleteInTransaction(ctx context.Context, tx *sql.Tx, id, mediaRoot string, keepPinned bool, rule *authority.OwnerRule) ([]string,
	error) {
	targets, err := deleteTargets(ctx, tx, id, rule)
	if err != nil {
		return nil, err
	}
	if err := s.deleteWalked(ctx, tx, targets, mediaRoot, keepPinned); err != nil {
		return nil, err
	}
	return targets, nil
}

// deleteWalked enforces pin and idle guards, retires targets, advances conversation generations, and deletes database rows.
func (s *store) deleteWalked(ctx context.Context, tx *sql.Tx, targets []string, mediaRoot string, keepPinned bool) error {
	if keepPinned {
		if err := requireUnpinned(ctx, tx, targets); err != nil {
			return err
		}
	}
	if err := s.requireIdle(ctx, tx, targets...); err != nil {
		return err
	}
	elsewhere, err := s.mediaElsewhere(ctx, tx, targets, mediaRoot)
	if err != nil {
		return err
	}
	if err := retire(ctx, tx, targets, nil, mediaRoot); err != nil {
		return err
	}
	for _, target := range targets {
		if err := retireMedia(ctx, tx, elsewhere[target]); err != nil {
			return err
		}
	}
	for _, target := range targets {
		if err := bumpConversation(ctx, tx, target, sessions.EndReset); err != nil {
			return err
		}
	}
	return deleteRows(ctx, tx, targets)
}

// removing collects orphaned child IDs and profile groupings for targets before deletion.
func removing(ctx context.Context, q querier, targets []string) ([]string, map[string][]string, error) {
	var orphans []string
	for _, chunk := range chunks(targets) {
		rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE parent_session_id IN (`+marks(len(chunk))+`) ORDER BY id`, strings2any(chunk)...)
		if err != nil {
			return nil, nil, err
		}
		children, err := collect(rows)
		if err != nil {
			return nil, nil, err
		}
		for _, child := range children {
			if !slices.Contains(targets, child) && !slices.Contains(orphans, child) {
				orphans = append(orphans, child)
			}
		}
	}
	byProfile, err := profilesOf(ctx, q, targets)
	return orphans, byProfile, err
}

// rootOf returns the media root for the profile containing id.
func (s *store) rootOf(byProfile map[string][]string, id string) string {
	for profile, ids := range byProfile {
		if slices.Contains(ids, id) {
			return s.mediaRoot(profile)
		}
	}
	return ""
}

// mediaElsewhere collects hosted media references for target sessions belonging to profiles other than targets[0]'s profile.
func (s *store) mediaElsewhere(ctx context.Context, q querier, targets []string, mediaRoot string) (map[string][]*jsonx.Object, error) {
	if mediaRoot == "" || len(targets) < 2 {
		return nil, nil
	}
	byProfile, err := profilesOf(ctx, q, targets)
	if err != nil {
		return nil, err
	}
	elsewhere := map[string][]*jsonx.Object{}
	for _, profile := range slices.Sorted(maps.Keys(byProfile)) {
		if slices.Contains(byProfile[profile], targets[0]) {
			continue
		}
		root := s.mediaRoot(profile)
		for _, id := range byProfile[profile] {
			if elsewhere[id], err = storedMedia(ctx, q, id, root); err != nil {
				return nil, err
			}
		}
	}
	return elsewhere, nil
}

// gone notifies watchers, OnOwning listeners, and delete hooks after sessions are removed.
func (s *store) gone(ctx context.Context, removed, orphans []string, byProfile map[string][]string, primary string) {
	s.changed(append(slices.Clone(removed), orphans...)...)
	s.registry.Owning()
	s.deleted(ctx, byProfile, "delete", primary)
}

// sameIDs reports whether a and b contain the same unique IDs regardless of order.
func sameIDs(a, b []string) bool {
	return slices.Equal(slices.Compact(slices.Sorted(slices.Values(a))), slices.Compact(slices.Sorted(slices.Values(b))))
}

// transcriptMark reads the session's current Seen counters, or false if the session does not exist.
func transcriptMark(ctx context.Context, q querier, id string) (sessions.Seen, bool, error) {
	var mark sessions.Seen
	err := q.QueryRowContext(ctx, `SELECT stored_messages, COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?1), 0), transcript_revision
		FROM sessions WHERE id = ?1`, id).Scan(&mark.Count, &mark.Last, &mark.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Seen{}, false, nil
	}
	return mark, err == nil, err
}

// profilesOf groups existing session IDs by their profile.
func profilesOf(ctx context.Context, q querier, ids []string) (map[string][]string, error) {
	byProfile := map[string][]string{}
	for _, chunk := range chunks(ids) {
		rows, err := q.QueryContext(ctx, `SELECT id, profile FROM sessions WHERE id IN (`+marks(len(chunk))+`) ORDER BY id`, strings2any(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, profile string
			if err := rows.Scan(&id, &profile); err != nil {
				rows.Close()
				return nil, err
			}
			byProfile[profile] = append(byProfile[profile], id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return byProfile, nil
}

// deleteRows unparents child sessions, records spill candidates, deletes child rows and sessions, and prunes unused prompts.
func deleteRows(ctx context.Context, tx *sql.Tx, ids []string) error {
	if err := retireSpill(ctx, tx, ids); err != nil {
		return err
	}
	for _, id := range ids {
		for _, query := range []string{
			`UPDATE sessions SET parent_session_id = NULL, runtime_revision = runtime_revision + 1 WHERE parent_session_id = ?`,
			`DELETE FROM messages WHERE session_id = ?`,
			`DELETE FROM session_notes WHERE session_id = ?`,
			`DELETE FROM session_delegations WHERE session_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, unusedPrompts)
	return err
}

// Clear removes all idle sessions, subagent records, delegation rows, and gateway records for profile, plus sidecar files on commit.
func (s *store) Clear(ctx context.Context, profile string) error {
	var ids []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		ids = nil
		// Reject if any session in the profile is owned by another live process.
		if err := s.checkProfile(ctx, tx, profile); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE profile = ? ORDER BY id`, profile)
		if err != nil {
			return err
		}
		found, err := collect(rows)
		if err != nil {
			return err
		}
		// Reject if any session in the profile has pending work or an active turn.
		if err := s.requireIdle(ctx, tx, found...); err != nil {
			return err
		}
		if err := retire(ctx, tx, found, nil, s.mediaRoot(profile)); err != nil {
			return err
		}
		if err := deleteRows(ctx, tx, found); err != nil {
			return err
		}
		// Remove subagent records belonging to the cleared profile.
		if err := clearSubagents(ctx, tx, profile); err != nil {
			return err
		}
		// Remove delegation ledger rows belonging to the cleared profile.
		if err := clearDelegations(ctx, tx, profile); err != nil {
			return err
		}
		if err := purgeIdentity(ctx, tx, profile); err != nil {
			return err
		}
		ids = found
		return nil
	})
	if err == nil {
		s.changed()
		// Refresh ownership listeners in case this process owned cleared sessions.
		s.registry.Owning()
		s.registry.Cleared(ctx, s.config.In(profile), ids)
	}
	return s.failed(err)
}
