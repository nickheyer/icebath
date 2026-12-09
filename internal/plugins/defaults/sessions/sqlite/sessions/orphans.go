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

// The repair of chat app sessions that lost their chat identity, and the prune of keyed sessions that never ran a turn, on the routing
// facet. An orphan is a session of a chat app that holds messages and has no session key, so no chat finds it again. Its donor is the
// keyed session it continued: the parent it names, or without a parent the one keyed session of its chat app that fell quiet just before
// it started. The reads of orphans and donors are in routes.go

const (
	// donorKeptEnds lists, as SQL text, the end reasons an adoption leaves on a donor that ended already: the end by a summary, which
	// every walk of a compression chain follows, and the end by a reset, which the lineage check of a local conversation reads. A donor
	// that ended for any other reason takes sessions.EndSupersededByRepair, so no recovery takes it up again
	donorKeptEnds = `'` + sessions.EndCompression + `', '` + sessions.EndReset + `'`
	// adoptOrphanSQL gives the orphan ?9 the session key ?1 of its donor while the orphan has none, and fills each empty chat, chat kind,
	// thread, user, origin and display name of the orphan with the donor's, ?2 to ?7, and an empty parent with the donor ?8
	adoptOrphanSQL = `UPDATE sessions SET session_key = ?1, chat_id = COALESCE(NULLIF(chat_id, ''), NULLIF(?2, '')),
		chat_type = COALESCE(NULLIF(chat_type, ''), NULLIF(?3, '')), thread_id = COALESCE(NULLIF(thread_id, ''), NULLIF(?4, '')),
		user_id = COALESCE(NULLIF(user_id, ''), NULLIF(?5, '')), origin_json = COALESCE(NULLIF(origin_json, ''), NULLIF(?6, '')),
		display_name = COALESCE(NULLIF(display_name, ''), NULLIF(?7, '')), parent_session_id = COALESCE(NULLIF(parent_session_id, ''), ?8)
		WHERE id = ?9 AND COALESCE(session_key, '') = ''`
	// supersedeDonorSQL ends the donor ?3 at ?1 for the reason ?2. A donor that ended already keeps its end time, and its reason too when
	// that is one of donorKeptEnds
	supersedeDonorSQL = `UPDATE sessions SET ended_at = COALESCE(ended_at, ?1),
		end_reason = CASE WHEN ended_at IS NOT NULL AND end_reason IN (` + donorKeptEnds + `) THEN end_reason ELSE ?2 END WHERE id = ?3`
	// neverActiveWhere holds for a session row s of a chat app that never ran a turn: keyed, open, untitled and never active, with no
	// message, tool call, model call or token counted and no stored message, neither pinned nor archived. It binds the profile twice, an
	// empty one matching every profile, and then the time the session must have started before
	neverActiveWhere = `COALESCE(s.session_key, '') <> '' AND s.ended_at IS NULL AND COALESCE(s.title, '') = '' AND s.last_activity_at IS NULL
		AND s.message_count = 0 AND s.tool_call_count = 0 AND s.api_call_count = 0 AND s.input_tokens = 0 AND s.output_tokens = 0
		AND s.pinned = 0 AND s.archived = 0 AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id)
		AND (? = '' OR s.profile = ?) AND s.started_at < ?`
	// neverActiveStill reads which sessions of a JSON list neverActiveWhere still holds for. It binds the list and then the binds of
	// neverActiveWhere
	neverActiveStill = `SELECT s.id FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?)) AND ` + neverActiveWhere
	// routesByNamed counts, by the session each names, the routing rows in any scope that name a session of a JSON list, the routes that
	// routesNaming counts
	routesByNamed = `SELECT ` + routeNamed + `, COUNT(*) FROM gateway_routing WHERE ` + routeNamed + ` IN (SELECT value FROM json_each(?))
		AND ` + routeNamesText + ` GROUP BY 1`
)

// neverActiveSQL reads the sessions neverActiveWhere holds for, oldest started first, with the session key, the chat app, the chat, the
// chat kind, the user and the start of each
var neverActiveSQL = `SELECT s.id, s.session_key, ` + surfaceOf("s") + `, COALESCE(s.chat_id, ''), COALESCE(s.chat_type, ''),
	COALESCE(s.user_id, ''), s.started_at FROM sessions s WHERE ` + neverActiveWhere + ` ORDER BY s.started_at, s.id`

// orphanCells is one row of orphansSQL: the orphan, its chat app, its user, its start, its parent, its profile, its most recent trusted
// time and the count of its stored messages
type orphanCells struct {
	id, surface, user string
	started           sql.NullFloat64
	parent, profile   string
	active            sql.NullFloat64
	messages          int
}

// donorCells names one donor that a donor read found, by its id and its session key
type donorCells struct{ id, key string }

// orphanTime returns the time a stored cell holds, and the zero time for a cell that holds none
func orphanTime(cell sql.NullFloat64) time.Time {
	if !cell.Valid {
		return time.Time{}
	}
	return fromSeconds(cell.Float64)
}

// orphanRows reads every orphan of the profile, or of every profile for an empty one, oldest started first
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

// donorsOf runs a donor read, lineageDonor or contiguityDonors, and returns the donors it found. Both give donorColumns first, whose id and
// session key name the donor, and the contiguity read gives the donor's recency after them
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

// Orphans reads every orphan and the donor each names in one read. A donor is fenced to the orphan's own profile, and every orphan whose
// donor another orphan names too is left unadoptable with its donor still named. The window is the gap as given, so a gap of zero admits
// only a donor that fell quiet at the orphan's start and a negative one admits none.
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
	// claims counts the orphans that name each donor
	claims := map[string]int{}
	for _, row := range found {
		orphan := sessions.Orphan{ID: row.id, Surface: row.surface, Messages: row.messages, Started: orphanTime(row.started),
			Active: orphanTime(row.active)}
		var donors []donorCells
		evidence := sessions.EvidenceLineage
		if row.parent != "" {
			// A recorded parent is the evidence, whatever time lies between the two, and an orphan with a parent never falls back to the window
			if donors, err = donorsOf(ctx, db, lineageDonor, row.parent, row.surface, row.profile); err != nil {
				return nil, err
			}
			if len(donors) == 0 {
				orphan.Reason = "the parent session carries no chat identity of this chat app"
			}
		} else {
			evidence = sessions.EvidenceContiguity
			// A start the store does not hold reads as 0, and an orphan without a trusted time binds no recency, which names no donor
			started := row.started.Float64
			if donors, err = donorsOf(ctx, db, contiguityDonors, row.id, row.surface, row.user, started-gap.Seconds(), started+gap.Seconds(),
				row.active, row.profile); err != nil {
				return nil, err
			}
			switch {
			case len(donors) == 0:
				orphan.Reason = fmt.Sprintf("no keyed session of this chat app fell quiet within %.0fs of this session's start", gap.Seconds())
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
	// At most one unkeyed session continues the chat of one donor, so two that claim the same donor are both left for a person to judge
	for i := range out {
		if out[i].Adoptable && claims[out[i].Donor] > 1 {
			out[i].Adoptable = false
			out[i].Reason = "ambiguous: more than one unkeyed session claims this donor"
		}
	}
	return out, nil
}

// AdoptOrphan reads both sessions again inside its write, so a report that went stale since it was read adopts nothing. The orphan takes
// the key only while it still has none, so of two adoptions of one orphan exactly one wins. A donor that ended by a summary or by a reset
// keeps that end, which its compression chain or its local conversation is read by.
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

// NeverActive reads the sessions in one read.
func (r routing) NeverActive(ctx context.Context, profile string, olderThan time.Duration) ([]sessions.NeverActive, error) {
	if olderThan < 0 {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "older_than", "a negative age would match every never active session")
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

// PruneNeverActive reads the candidates with NeverActive, keeps those that are each their whole conversation in a second read, and
// deletes them with pruneListed, which checks each one again inside its write. No candidate answers the zero counts with empty lists and
// writes nothing.
func (r routing) PruneNeverActive(ctx context.Context, profile string, olderThan time.Duration) (sessions.NeverActivePrune, error) {
	found, err := r.NeverActive(ctx, profile, olderThan)
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	// The write checks the age again against a cutoff taken after the read, which every session the read found old enough passes too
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

// loneCandidates returns, sorted and in one read, the ids of the sessions found that are each their whole conversation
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

// standsAlone reports whether the session is its whole conversation: no local conversation lists another segment beside it, and no
// summary continues it or was continued by it. A delete of a session that is not alone takes the rest of its conversation with it, the
// history and the queued work of a conversation that ran turns, so the prune leaves it. A local conversation whose receipt does not
// validate is not known to hold the session alone, and no delete can walk it, so the prune leaves that session too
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

// pruneHeld reports whether the guard of a delete refused because live work holds a session the delete would remove: a turn or a
// summary running in it, another live process running it, or an input or a worker on it that waits, runs or has an unknown outcome
func pruneHeld(err error) bool {
	if fault.GuardRefusal(err) {
		return true
	}
	refusal, ok := errors.AsType[*fault.Refusal](err)
	return ok && (refusal.Reason == fault.ReasonSessionBusy || refusal.Reason == fault.ReasonUnknownExecution)
}

// pruneListed deletes the sessions of ids, the sorted candidates that NeverActive found for the profile, in one write that checks each one
// again first. A session another writer deleted since is listed as deleted with its routes counted, so the sweep after the commit takes
// the routes left behind, and it counts as no session this prune deleted. A session that neverActiveWhere no longer holds for at cutoff,
// or that is no longer its whole conversation, stays and counts nowhere. A session that a live turn, a live summary, another live process
// or live input holds, itself or a subagent session its delete would take, stays and counts as skipped. A session the delete of one
// before it took along counts as deleted. The routes of every candidate are counted before the first delete of the write, and the delete
// of each session drops the routes that name it. After the commit the watchers, the owning listeners and the delete hooks hear about the
// removed sessions, whose files beside the store go, and the sweep takes the routes that a save brought back meanwhile. A failure of
// that sweep is returned with what the committed delete did
func (r routing) pruneListed(ctx context.Context, profile string, cutoff float64, ids []string) (sessions.NeverActivePrune, error) {
	listed, err := json.Marshal(ids)
	if err != nil {
		return sessions.NeverActivePrune{}, err
	}
	var pruned sessions.NeverActivePrune
	// byProfile has the removed sessions by the profile each one was on as the rows went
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
			// The inputs the delete retires record their hosted documents under the media root of the profile of each session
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
		// This process may have run one of the removed sessions, so the registry tells every OnOwning listener to check its sessions again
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

// namedRouteCounts returns how many routing rows in any scope name each session of the JSON list, leaving out a session no route names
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
