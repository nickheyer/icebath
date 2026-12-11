package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// Orphaned chat-app session repair and stale unstarted session pruning for the routing facet.
// An orphan is a chat-app session with messages and no session_key; its donor is parent_id or the most recent active keyed session
// within the contiguity window. Route queries live in routes.go.

const (
	// donorKeptEnds lists SQL end_reason values preserved on already-ended donors (summary chains and resets);
	// other ended donors receive sessions.EndSupersededByRepair.
	donorKeptEnds = `'` + sessions.EndCompression + `', '` + sessions.EndReset + `'`
	// adoptOrphanSQL assigns donor session_key ?1 and fills empty chat/user/origin/display_name/parent_id fields on orphan ?9.
	adoptOrphanSQL = `UPDATE sessions SET session_key = ?1, chat_id = COALESCE(NULLIF(chat_id, ''), NULLIF(?2, '')),
		chat_type = COALESCE(NULLIF(chat_type, ''), NULLIF(?3, '')), thread_id = COALESCE(NULLIF(thread_id, ''), NULLIF(?4, '')),
		user_id = COALESCE(NULLIF(user_id, ''), NULLIF(?5, '')), origin_json = COALESCE(NULLIF(origin_json, ''), NULLIF(?6, '')),
		display_name = COALESCE(NULLIF(display_name, ''), NULLIF(?7, '')), parent_session_id = COALESCE(NULLIF(parent_session_id, ''), ?8)
		WHERE id = ?9 AND COALESCE(session_key, '') = ''`
	// supersedeDonorSQL ends donor ?3 at ?1 with reason ?2 while preserving any existing ended_at and donorKeptEnds reasons.
	supersedeDonorSQL = `UPDATE sessions SET ended_at = COALESCE(ended_at, ?1), abandoned_by = '',
		end_reason = CASE WHEN ended_at IS NOT NULL AND end_reason IN (` + donorKeptEnds + `) THEN end_reason ELSE ?2 END WHERE id = ?3`
	// neverActiveWhere matches keyed, open, untitled chat-app sessions with no activity, counters, stored messages, pins, or archives
	// started before cutoff (binding profile twice and cutoff timestamp once).
	neverActiveWhere = `COALESCE(s.session_key, '') <> '' AND s.ended_at IS NULL AND COALESCE(s.title, '') = '' AND s.last_activity_at IS NULL
		AND s.message_count = 0 AND s.tool_call_count = 0 AND s.api_call_count = 0 AND s.input_tokens = 0 AND s.output_tokens = 0
		AND s.pinned = 0 AND s.archived = 0 AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id)
		AND (? = '' OR s.profile = ?) AND s.started_at < ?`
	// neverActiveStill filters a JSON session ID list by neverActiveWhere.
	neverActiveStill = `SELECT s.id FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?)) AND ` + neverActiveWhere
	// routesByNamed counts routing rows across all scopes referencing each session ID in a JSON list.
	routesByNamed = `SELECT ` + routeNamed + `, COUNT(*) FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?))
		AND ` + routeNamesText + ` GROUP BY 1`
)

// neverActiveSQL queries sessions matching neverActiveWhere ordered oldest-first.
var neverActiveSQL = `SELECT s.id, s.session_key, ` + surfaceOf("s") + `, COALESCE(s.chat_id, ''), COALESCE(s.chat_type, ''),
	COALESCE(s.user_id, ''), s.started_at FROM sessions s WHERE ` + neverActiveWhere + ` ORDER BY s.started_at, s.id`

// orphanCells scans one row of orphansSQL.
type orphanCells struct {
	id, surface, user string
	started           sql.NullFloat64
	parent, profile   string
	active            sql.NullFloat64
	messages          int
}

// donorCells stores a candidate donor's session id and session_key.
type donorCells struct{ id, key string }

// orphanTime decodes a stored numeric timestamp or returns zero time.
func orphanTime(cell sql.NullFloat64) time.Time {
	if !cell.Valid {
		return time.Time{}
	}
	return fromSeconds(cell.Float64)
}

// orphanRows reads orphan sessions for profile (or all profiles when empty), oldest-first.
func orphanRows(ctx context.Context, q querier, profile string) ([]orphanCells, error) {
	rows, err := q.QueryContext(ctx, orphansSQL, profile)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orphanCells
	for rows.Next() {
		var row orphanCells
		if err := rows.Scan(&row.id, &row.surface, &row.user, &row.started, &row.parent, &row.profile, &row.active, &row.messages); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// donorsOf runs lineageDonor or contiguityDonors and returns matching donors.
func donorsOf(ctx context.Context, q querier, query string, args ...any) ([]donorCells, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []donorCells
	for rows.Next() {
		var found donorCells
		cells := make([]any, len(columns))
		cells[0], cells[1] = &found.id, &found.key
		for i := 2; i < len(cells); i++ {
			cells[i] = new(any)
		}
		if err := rows.Scan(cells...); err != nil {
			return nil, err
		}
		out = append(out, found)
	}
	return out, rows.Err()
}

// Orphans lists unkeyed chat-app sessions with messages and their candidate donors within the same profile.
// Donors claimed by multiple orphans stay unadoptable. A zero gap matches exact timestamps only; a negative gap matches none.
func (r routing) Orphans(ctx context.Context, profile string, gap time.Duration) ([]sessions.Orphan, error) {
	db, done, err := r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	found, err := orphanRows(ctx, db, profile)
	if err != nil {
		return nil, err
	}
	out := make([]sessions.Orphan, 0, len(found))
	// claims tracks how many orphans claim each donor.
	claims := map[string]int{}
	for _, row := range found {
		orphan := sessions.Orphan{ID: row.id, Surface: row.surface, Messages: row.messages, Started: orphanTime(row.started),
			Active: orphanTime(row.active)}
		var donors []donorCells
		evidence := sessions.EvidenceLineage
		if row.parent != "" {
			// Recorded parent_id takes precedence regardless of elapsed time without falling back to the window.
			if donors, err = donorsOf(ctx, db, lineageDonor, row.parent, row.surface, row.profile); err != nil {
				return nil, err
			}
			if len(donors) == 0 {
				orphan.Reason = "the parent session has no chat identity for this chat app"
			}
		} else {
			evidence = sessions.EvidenceContiguity
			// Missing start time defaults to 0; orphans without a trusted timestamp cannot match recency.
			started := row.started.Float64
			if donors, err = donorsOf(ctx, db, contiguityDonors, row.id, row.surface, row.user, started-gap.Seconds(), started+gap.Seconds(),
				row.active, row.profile); err != nil {
				return nil, err
			}
			switch {
			case len(donors) == 0:
				orphan.Reason = fmt.Sprintf("no keyed session of this chat app went quiet within %.0fs of this session's start", gap.Seconds())
			case len(donors) > 1:
				orphan.Reason = "ambiguous: more than one keyed session matches this window"
				donors = nil
			}
		}
		if len(donors) == 1 {
			orphan.Donor, orphan.Key, orphan.Evidence, orphan.Adoptable = donors[0].id, donors[0].key, evidence, true
			claims[orphan.Donor]++
		}
		out = append(out, orphan)
	}
	// Leave multiple orphans claiming the same donor unadoptable for manual resolution.
	for i := range out {
		if out[i].Adoptable && claims[out[i].Donor] > 1 {
			out[i].Adoptable = false
			out[i].Reason = "ambiguous: more than one unkeyed session claims this donor"
		}
	}
	return out, nil
}

// AdoptOrphan re-verifies both sessions inside the write transaction, ensuring idempotent assignment while unkeyed
// and preserving summary/reset end reasons on donors.
func (r routing) AdoptOrphan(ctx context.Context, profile, orphan, donor string) (bool, error) {
	if orphan == "" || donor == "" || orphan == donor {
		return false, nil
	}
	var adopted bool
	err := r.s.write(ctx, func(tx *sql.Tx) error {
		adopted = false
		var key, chat, kind, thread, user, origin, display, surface, owner string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(d.session_key, ''), COALESCE(d.chat_id, ''), COALESCE(d.chat_type, ''),
			COALESCE(d.thread_id, ''), COALESCE(d.user_id, ''), COALESCE(d.origin_json, ''), COALESCE(d.display_name, ''), `+surfaceOf("d")+`,
			d.profile FROM sessions d WHERE d.id = ?`, donor).Scan(&key, &chat, &kind, &thread, &user, &origin, &display, &surface, &owner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var orphanKey, orphanSurface, orphanOwner string
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(o.session_key, ''), `+surfaceOf("o")+`, o.profile FROM sessions o WHERE o.id = ?`,
			orphan).Scan(&orphanKey, &orphanSurface, &orphanOwner)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if key == "" || orphanKey != "" || surface != orphanSurface || owner != orphanOwner || (profile != "" && owner != profile) {
			return nil
		}
		taken, err := rowsChanged(ctx, tx, adoptOrphanSQL, key, chat, kind, thread, user, origin, display, donor, orphan)
		if err != nil || taken == 0 {
			return err
		}
		if _, err := endAndBump(ctx, tx, supersedeDonorSQL, []any{now(), sessions.EndSupersededByRepair, donor}, donor,
			sessions.EndSupersededByRepair); err != nil {
			return err
		}
		adopted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if adopted {
		r.s.changed(orphan, donor)
	}
	return adopted, nil
}

// NeverActive returns stale unstarted sessions matching neverActiveWhere in a single read.
func (r routing) NeverActive(ctx context.Context, profile string, olderThan time.Duration) ([]sessions.NeverActive, error) {
	if olderThan < 0 {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "older_than", "older_than must be non-negative")
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, neverActiveSQL, profile, profile, now()-olderThan.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sessions.NeverActive{}
	for rows.Next() {
		var found sessions.NeverActive
		var started float64
		if err := rows.Scan(&found.ID, &found.Key, &found.Surface, &found.Chat, &found.ChatType, &found.User, &started); err != nil {
			return nil, err
		}
		found.Started = fromSeconds(started)
		out = append(out, found)
	}
	return out, rows.Err()
}

// PruneNeverActive selects candidates via NeverActive, filters to standalone conversations in a second read,
// and deletes them via pruneListed with in-transaction revalidation.
func (r routing) PruneNeverActive(ctx context.Context, profile string, olderThan time.Duration) (sessions.NeverActivePrune, error) {
	found, err := r.NeverActive(ctx, profile, olderThan)
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	// Re-check age inside the write against a cutoff computed after the initial read.
	cutoff := now() - olderThan.Seconds()
	ids, err := r.loneCandidates(ctx, found)
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	if len(ids) == 0 {
		return sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}}, nil
	}
	return r.pruneListed(ctx, profile, cutoff, ids)
}

// loneCandidates filters ids to sessions that form complete standalone conversations.
func (r routing) loneCandidates(ctx context.Context, found []sessions.NeverActive) ([]string, error) {
	if len(found) == 0 {
		return nil, nil
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var ids []string
	for _, candidate := range found {
		alone, err := standsAlone(ctx, db, candidate.ID)
		if err != nil {
			return nil, err
		}
		if alone {
			ids = append(ids, candidate.ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// standsAlone reports whether id is a complete standalone conversation with no sibling segments, summary chains,
// or unreadable local conversation receipts.
func standsAlone(ctx context.Context, q querier, id string) (bool, error) {
	_, lineage, err := localLineage(ctx, q, id)
	if refusal, ok := errors.AsType[*fault.Refusal](err); ok && refusal.Reason == fault.ReasonStorageUnavailable {
		return false, nil
	}
	if err != nil || len(lineage) > 1 {
		return false, err
	}
	steps, err := continuationEdges(ctx, q, id)
	return len(steps) == 0, err
}

// pruneHeld reports whether deletion was refused due to active work (live turn, summary, foreign owner, pending input, or unknown execution).
func pruneHeld(err error) bool {
	if fault.GuardRefusal(err) {
		return true
	}
	refusal, ok := errors.AsType[*fault.Refusal](err)
	return ok && (refusal.Reason == fault.ReasonSessionBusy || refusal.Reason == fault.ReasonUnknownExecution)
}

// pruneListed deletes standalone never-active candidates for profile in one write transaction with guard and state checks.
// Deleted counts include cascaded subagents; sessions modified or removed since the read stay skipped or uncounted.
// After commit, watchers, owning listeners, delete hooks, and post-commit route cleanup run.
func (r routing) pruneListed(ctx context.Context, profile string, cutoff float64, ids []string) (sessions.NeverActivePrune, error) {
	listed, err := json.Marshal(ids)
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	var pruned sessions.NeverActivePrune
	// byProfile tracks deleted session IDs grouped by their prior profile.
	var byProfile map[string][]string
	err = r.s.write(ctx, func(tx *sql.Tx) error {
		pruned, byProfile = sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}}, map[string][]string{}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, string(listed))
		if err != nil {
			return err
		}
		present, err := collect(rows)
		if err != nil {
			return err
		}
		if rows, err = tx.QueryContext(ctx, neverActiveStill, string(listed), profile, profile, cutoff); err != nil {
			return err
		}
		still, err := collect(rows)
		if err != nil {
			return err
		}
		routes, err := namedRouteCounts(ctx, tx, string(listed))
		if err != nil {
			return err
		}
		exists, idle := map[string]bool{}, map[string]bool{}
		for _, id := range present {
			exists[id] = true
		}
		for _, id := range still {
			idle[id] = true
		}
		removed := map[string]bool{}
		for _, id := range ids {
			switch {
			case !exists[id]:
				pruned.Deleted = append(pruned.Deleted, id)
				pruned.Routes += routes[id]
				continue
			case removed[id]:
				pruned.Sessions++
				pruned.Deleted = append(pruned.Deleted, id)
				pruned.Routes += routes[id]
				continue
			case !idle[id]:
				continue
			}
			alone, err := standsAlone(ctx, tx, id)
			if err != nil {
				return err
			}
			if !alone {
				continue
			}
			targets, err := deleteTargets(ctx, tx, id, nil)
			if err != nil {
				return err
			}
			if err := r.s.requireIdle(ctx, tx, targets...); err != nil {
				if pruneHeld(err) {
					pruned.Skipped++
					continue
				}
				return err
			}
			owners, err := profilesOf(ctx, tx, targets)
			if err != nil {
				return err
			}
			// Record hosted document media candidates from retired inputs under each deleted session's profile media root.
			went, err := r.s.deleteInTransaction(ctx, tx, id, r.s.rootOf(owners, id), false, nil)
			if err != nil {
				return err
			}
			for owner, members := range owners {
				byProfile[owner] = append(byProfile[owner], members...)
			}
			for _, gone := range went {
				removed[gone] = true
			}
			pruned.Sessions++
			pruned.Deleted = append(pruned.Deleted, id)
			pruned.Routes += routes[id]
		}
		pruned.Removed = slices.Sorted(maps.Keys(removed))
		return nil
	})
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	if len(pruned.Removed) > 0 {
		r.s.changed(pruned.Removed...)
		// Notify OnOwning listeners in case this process owned any of the deleted sessions.
		r.s.registry.Owning()
		primary := ""
		if len(pruned.Deleted) == 1 && pruned.Skipped == 0 {
			primary = pruned.Deleted[0]
		}
		r.s.deleted(ctx, byProfile, "delete", primary)
	}
	if _, err := r.SweepRoutes(ctx, pruned.Deleted); err != nil {
		return pruned, err
	}
	return pruned, nil
}

// namedRouteCounts counts routing entries across all scopes referencing any session in a JSON ID list.
func namedRouteCounts(ctx context.Context, q querier, listed string) (map[string]int, error) {
	rows, err := q.QueryContext(ctx, routesByNamed, listed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var named string
		var count int
		if err := rows.Scan(&named, &count); err != nil {
			return nil, err
		}
		counts[named] = count
	}
	return counts, rows.Err()
}
