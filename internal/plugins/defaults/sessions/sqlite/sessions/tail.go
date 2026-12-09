package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The newest page of a compression lineage, read from its newest sessions alone. A read over a lineage folds the rows of every session of
// it at once, because the copies of a message cross sessions: a continuation carries rows of its parent with their uids. The newest
// messages are the ones no earlier session can change, so a latest page is read from the last k sessions, k being 1, 2, 4 and so on, and
// kept when no earlier session can change it.
//
// The lineage folds join rows by message uid alone and decide each uid by its own rows. So a message of the newest sessions is reached when
// a row of an earlier session, in any state, has its uid. The reach is the highest row id of the earlier sessions, raised to the highest id
// of the rows of every reached message. A message placed past the reach has the same rows, the same shown row and the same place in the
// fold of the newest sessions as in the fold of the whole lineage. Every other message of the whole lineage is placed at or before the
// reach, because a slot is never above the id of its row. So the messages placed past the reach are the end of the whole lineage's list, in
// the same order. The page is kept when it lies inside them with at least one of them before it, so the whole read cuts the same page and
// also reports more. A read before a cursor is tried only when the cursor's durable id is past the reach, because only then is every
// message the cursor can name past it. Otherwise the next, larger set of sessions is read, and once that would be the whole lineage the
// caller reads the whole lineage

// lineageStates reads the state of each row of the sessions that the filter keeps, in id order and without bodies: its slot, its id, its
// uid, and whether it is folded, taken back or for the model alone. A read over a lineage folds these states and then reads the bodies of
// the rows the page returns. The ids are selected on the session index first and the rows fetched by id, so the rows come in id order
// without a sort: ordering the rows of several sessions by id would copy every row into a temporary b-tree
func lineageStates(ctx context.Context, q querier, segments []string, filter string) ([]placedRow, error) {
	listed, err := json.Marshal(segments)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(display_slot, id), id, message_uid, active, compacted, model_only FROM messages
		WHERE id IN (SELECT id FROM messages WHERE session_id IN (SELECT value FROM json_each(?))`+filter+`) ORDER BY id`, string(listed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []placedRow
	for rows.Next() {
		var row placedRow
		var active, compacted, modelOnly int
		m := &sessionsv1.Message{}
		if err := rows.Scan(&row.Slot, &m.Id, &m.Uid, &active, &compacted, &modelOnly); err != nil {
			return nil, err
		}
		m.Compacted, m.Removed, m.ModelOnly = compacted != 0, active == 0 && compacted == 0, modelOnly != 0
		row.Message = m
		states = append(states, row)
	}
	return states, rows.Err()
}

// shownEntries turns folded rows into the entries a page is cut from. The place of a message is the id of the first row stored with its
// uid, so it is both the position and the durable id of its entry, and the row the fold kept for it is the row the page returns
func shownEntries(folded []placedRow) []shownEntry {
	entries := make([]shownEntry, len(folded))
	for i, row := range folded {
		entries[i] = shownEntry{First: row.Slot, Rep: row.Message.GetId(), Position: row.Slot}
	}
	return entries
}

// tailPage cuts the latest page of a read over the lineage segments, oldest session first, from the newest sessions alone, and reports
// whether it did. It does only for a page with more messages before it, which the whole read would cut the same way. It reports false for
// a read that is not latest, has no limit, or has a negative limit or offset, and for a page that reaches messages an earlier session can
// change, which only the whole read answers. filter and fold are the row filter and the fold of the read's view, the ones the whole read
// uses, and pageShown cuts the page, as it cuts the whole read's. Every statement runs on q, so the newest sessions and the earlier ones are
// read in the one view of the database the page is read in
func tailPage(ctx context.Context, q querier, segments []string, read sessions.Read, filter string, fold func([]placedRow) []placedRow) (
	[]shownEntry, bool, error) {
	if !read.Latest || read.Limit == nil || *read.Limit < 0 || read.Offset < 0 || len(segments) < 2 {
		return nil, false, nil
	}
	// below[i] is the highest row id of the first i sessions, 0 for none
	below := make([]int64, len(segments))
	for i, id := range segments[:len(segments)-1] {
		var highest sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT MAX(id) FROM messages WHERE session_id = ?`, id).Scan(&highest); err != nil {
			return nil, false, err
		}
		below[i+1] = max(below[i], highest.Int64)
	}
	for take := 1; take < len(segments); take *= 2 {
		start := len(segments) - take
		states, err := lineageStates(ctx, q, segments[start:], filter)
		if err != nil {
			return nil, false, err
		}
		reach, err := reachOf(ctx, q, segments[:start], below[start], states)
		if err != nil {
			return nil, false, err
		}
		if read.Before != nil && read.Before.Durable <= reach {
			continue
		}
		var tail []placedRow
		for _, row := range fold(states) {
			if row.Slot > reach {
				tail = append(tail, row)
			}
		}
		if page, more := pageShown(shownEntries(tail), read.Limit, read.Offset, true, read.Before); more {
			return page, true, nil
		}
	}
	return nil, false, nil
}

// reachOf returns how far the earlier sessions reach into the rows of the newest sessions: floor, the highest row id of the earlier
// sessions, raised to the highest id among the rows whose uid a row of an earlier session, in any state, has too. Each row of a uid is
// read, so the rows of a reached message are all reached
func reachOf(ctx context.Context, q querier, earlier []string, floor int64, rows []placedRow) (int64, error) {
	if len(rows) == 0 || len(earlier) == 0 {
		return floor, nil
	}
	var uids []string
	for _, row := range rows {
		uids = append(uids, row.Message.GetUid())
	}
	slices.Sort(uids)
	listedUIDs, err := json.Marshal(slices.Compact(uids))
	if err != nil {
		return 0, err
	}
	listedEarlier, err := json.Marshal(earlier)
	if err != nil {
		return 0, err
	}
	// Each pair of an earlier session and a uid is a seek on the session and uid index, and the rows found are folded into a set here, so
	// the read sorts nothing
	found, err := q.QueryContext(ctx, `SELECT message_uid FROM messages WHERE session_id IN (SELECT value FROM json_each(?))
		AND message_uid IN (SELECT value FROM json_each(?))`, string(listedEarlier), string(listedUIDs))
	if err != nil {
		return 0, err
	}
	held, err := collect(found)
	if err != nil {
		return 0, err
	}
	shared := make(map[string]bool, len(held))
	for _, uid := range held {
		shared[uid] = true
	}
	reach := floor
	for _, row := range rows {
		if shared[row.Message.GetUid()] {
			reach = max(reach, row.Message.GetId())
		}
	}
	return reach, nil
}
