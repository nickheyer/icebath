package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// emptySession selects the session with the id when it has no title, no message of any visibility and no session made from it
const emptySession = `SELECT 1 FROM sessions s WHERE s.id = ? AND COALESCE(s.title, '') = ''
	AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND NOT EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = s.id)`

// Delete deletes the session with what a delete of it reaches: the other sessions of its local conversation, its compression steps both
// ways and its subagent sessions, the session first and the rest sorted. Live work on any of them, or a live turn lease or summary lock
// of another writer, refuses the delete, and nothing is removed. The ids are retired for good, the inputs of each removed session record
// their media under the media root of its profile, the saved tool results its messages point at are recorded for the collection, and the
// sessions made from them stay without a parent. Once the delete commits, the session delete hooks hear about the removed sessions and
// their files beside the store go, once for each profile that a removed session was on, read in the transaction that removes them, so a
// subagent on another profile than its parent loses its files there.
func (s *store) Delete(ctx context.Context, id string) ([]string, error) {
	var removed, orphans []string
	// byProfile has the removed sessions by the profile that each one was on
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

// DeleteChecked deletes the session as Delete does, while the store still matches what the caller saw. It deletes nothing and returns
// an empty list when the ids Targets gives differ from check.Targets, or when a session in check.Seen no longer has the TranscriptMark
// the caller read. With check.Guarded, a session to delete that holds a live turn lease or summary lock refuses the delete with
// fault.WriteGuarded. It returns every id it removed.
func (s *store) DeleteChecked(ctx context.Context, id string, check sessions.DeleteCheck) ([]string, error) {
	var removed, orphans []string
	var byProfile map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed, orphans, byProfile = nil, nil, nil
		var one int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			// Targets gives no ids for a session the store does not have, so ids the caller saw differ from them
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
			// The refusal names the session asked for, never the member that holds the lease or the lock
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

// DeleteIfEmpty deletes the session when it has no title, no messages and no children, its conversation is the session alone, and no
// live process runs it and no live turn lease or summary lock holds it. The retirement of its id ages out after the retry horizon, so the
// id can be created again. It returns the removed id, or an empty list when it deleted nothing.
func (s *store) DeleteIfEmpty(ctx context.Context, id string) ([]string, error) {
	var removed []string
	var byProfile map[string][]string
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed, byProfile = nil, nil
		// A row whose first turn holds its lease but has not written yet reads as empty, so a held session is never a candidate, and
		// neither is one another live process runs
		switch err := s.requireUnleased(ctx, tx, id); {
		case fault.GuardRefusal(err):
			return nil
		case err != nil:
			if _, elsewhere := errors.AsType[*sessions.Elsewhere](err); elsewhere {
				return nil
			}
			return err
		}
		// An empty reset tip is still the target of its conversation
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
		// The check and the delete share the write, so a message that lands meanwhile keeps the session. A housekeeping delete, so its
		// marker ages out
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

// deleteInTransaction deletes the session under the owner rule inside the caller's write and returns the ids it removed: the targets of
// the delete walk, the session first and the rest sorted. A local receipt lineage on the walk that does not validate refuses
// storage_unavailable. With keepPinned a pinned session among the targets refuses session_pinned; then live work, or a live turn lease or
// summary lock of another writer, on any target refuses; then the targets are retired for good, with the inputs and executions they kept,
// and their rows go. mediaRoot is the media root of the profile of the session, under which the inputs of the targets on that profile
// record their hosted documents; a target on another profile records them under the root of its own profile, and an empty mediaRoot
// records none. The receipted delete command of the runtime authority runs it after its guard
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

// deleteWalked deletes the targets of a delete walk inside the caller's write: with keepPinned a pinned target refuses session_pinned,
// then requireIdle refuses live work and a live lease or lock on any target, then retire fences the targets for good, the chat of each
// target moves to its next conversation generation, so its prompt cache scope is never handed out again, and deleteRows removes the rows.
// The inputs of the targets on the profile of the first target record their media under mediaRoot, the media root of that profile, and
// those of a target on another profile under the root of its own profile, read before the retirement moves them and recorded after it.
// An empty mediaRoot records no hosted document for any target, as upstream records none without a media root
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

// removing reads, before the rows of the targets go, the sessions made from a target that the delete leaves without a parent, and the
// targets by the profile each one is on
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

// rootOf returns the media root of the profile whose sessions in byProfile hold the session, empty when none holds it
func (s *store) rootOf(byProfile map[string][]string, id string) string {
	for profile, ids := range byProfile {
		if slices.Contains(ids, id) {
			return s.mediaRoot(profile)
		}
	}
	return ""
}

// mediaElsewhere reads, while the ledger still holds them, the media that the inputs of each target on another profile than the first
// target's name, with the hosted documents among them under the media root of the target's own profile. It reads nothing for an empty
// mediaRoot, under which a delete records no hosted document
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

// gone tells the watchers about the removed sessions and the sessions they left without a parent, tells every OnOwning listener to check
// its sessions again, because this process may have owned a removed session, and runs the session delete hooks for each profile
func (s *store) gone(ctx context.Context, removed, orphans []string, byProfile map[string][]string, primary string) {
	s.changed(append(slices.Clone(removed), orphans...)...)
	s.registry.Owning()
	s.deleted(ctx, byProfile, "delete", primary)
}

// sameIDs reports whether the two lists hold the same ids, in any order and counting each id once
func sameIDs(a, b []string) bool {
	return slices.Equal(slices.Compact(slices.Sorted(slices.Values(a))), slices.Compact(slices.Sorted(slices.Values(b))))
}

// transcriptMark reads the TranscriptMark of the session: the message count the triggers keep, its highest message id and the revision
// the triggers move on every edit. It reports false when the store does not have the session
func transcriptMark(ctx context.Context, q querier, id string) (sessions.Seen, bool, error) {
	var mark sessions.Seen
	err := q.QueryRowContext(ctx, `SELECT stored_messages, COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?1), 0), transcript_revision
		FROM sessions WHERE id = ?1`, id).Scan(&mark.Count, &mark.Last, &mark.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Seen{}, false, nil
	}
	return mark, err == nil, err
}

// profilesOf returns the ids by the profile that each session is on, read in the transaction that removes them. An id that the store does
// not have is left out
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

// deleteRows deletes the sessions with the ids inside the caller's write, after retire fenced them in the same write. First the saved tool
// results that their messages point at are recorded as spill candidates, while the messages still exist. Then, for each session, the
// sessions made from it stay without a parent and their revision moves on, and its messages, notes and kept background delegations go;
// then the session rows go, with every row that follows a session row through a cascade, and the prompts that no session names any more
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

// Clear deletes every session on the profile with its subagent records, its delegation ledger rows and the gateway records for its chats.
// Live work on any of its sessions, or a live turn lease or summary lock of another writer, refuses the delete, and nothing is removed.
// The ids of its sessions are retired for good, with the media of their inputs recorded under the media root of the profile. Once the
// delete commits, the files that the removed sessions left beside the store go too, such as their set-aside messages in the folder that
// every profile shares, which outlive the profile folder otherwise. A profile delete runs it inside the hold of its act, which ctx
// carries, so the files go under that hold.
func (s *store) Clear(ctx context.Context, profile string) error {
	var ids []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		ids = nil
		// No session another live process runs is removed from under it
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
		// No input waiting for a session of the profile and no turn of one is dropped with it
		if err := s.requireIdle(ctx, tx, found...); err != nil {
			return err
		}
		if err := retire(ctx, tx, found, nil, s.mediaRoot(profile)); err != nil {
			return err
		}
		if err := deleteRows(ctx, tx, found); err != nil {
			return err
		}
		// The subagent records of the removed profile go with its sessions
		if err := clearSubagents(ctx, tx, profile); err != nil {
			return err
		}
		// The delegation ledger rows of the removed profile go with them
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
		// This process may have owned some of the removed sessions, so the registry tells every OnOwning listener to check its sessions
		// again.
		s.registry.Owning()
		s.registry.Cleared(ctx, s.config.In(profile), ids)
	}
	return s.failed(err)
}
