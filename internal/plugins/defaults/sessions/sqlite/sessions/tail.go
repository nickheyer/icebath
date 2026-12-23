package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Tail paging for compression lineages. Reading from the last k sessions (1, 2, 4, ...) succeeds whenever the resulting page lies past
// the reach of earlier segments (the highest row id of earlier segments, raised to the max row id of any message uid present in earlier
// segments). Before cursors are only attempted when the cursor's durable id exceeds that reach.

// lineageStates reads row metadata (slot, id, uid, compacted, removed, model_only) without bodies in id order, selecting matching ids via
// the session index first to avoid a temporary B-tree sort across segments.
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

// shownEntries converts folded rows into shownEntry values using each message's first row id as its durable position.
func shownEntries(folded []placedRow) []shownEntry {
	entries := make([]shownEntry, len(folded))
	for i, row := range folded {
		entries[i] = shownEntry{First: row.Slot, Rep: row.Message.GetId(), Position: row.Slot}
	}
	return entries
}

// tailPage slices the latest page of a lineage read from the trailing segments when earlier segments cannot affect it, returning false if
// a full-lineage read is required instead.
func tailPage(ctx context.Context, q querier, segments []string, read sessions.Read, filter string, fold func([]placedRow) []placedRow) (
	[]shownEntry, bool, error) {
	if !read.Latest || read.Limit == nil || *read.Limit < 0 || read.Offset < 0 || len(segments) < 2 {
		return nil, false, nil
	}
	// below[i] is the highest row id across the first i sessions, or 0 if empty.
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

// reachOf computes how far earlier segments reach into rows: the max row id of earlier segments, raised to the max row id among rows
// with a uid that also appears in earlier.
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
	// Seeking on (session_id, message_uid) avoids sorting; matching uids are collected in Go.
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
