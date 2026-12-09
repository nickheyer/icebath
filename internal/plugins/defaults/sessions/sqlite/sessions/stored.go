package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The reads behind a stored transcript that a client pages without attaching to its session: the shown messages of a lineage with their
// durable keys, one keyset page of a segment, the compaction handoffs that shown messages hold, the tool calls before a page and the
// counts that tell a poller's cursor an append from every other change. Every read that returns messages fills their reactions on the
// snapshot it read them from

// storedIDs returns the JSON array that json_each reads the values from, an empty array for none
func storedIDs[T any](values []T) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(values)
	return string(data), err
}

// handoffHolder returns the SQL condition for a row under the alias that can hold a compaction handoff: a user or assistant row that is a
// summary, or whose text or the text the model was sent holds the opening every summary handoff starts with. The caller binds
// sessions.SummaryPrefix to the parameter that opening names, and confirms each row it finds
func handoffHolder(alias, opening string) string {
	return alias + `.role IN ('user', 'assistant') AND (` + alias + `.summary = 1 OR instr(` + alias + `.content, ` + opening + `) > 0 OR instr(` +
		alias + `.api_content, ` + opening + `) > 0)`
}

func (s *store) Generations(ctx context.Context, id string, lineage []string) ([]sessions.Paged, error) {
	if len(lineage) == 0 {
		lineage = []string{id}
	}
	segments, err := storedIDs(lineage)
	if err != nil {
		return nil, err
	}
	var out []sessions.Paged
	err = s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = storedGenerations(ctx, tx, segments)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// storedGenerations reads through q the shown messages of the segments whose ids segments holds as a JSON list, with their keys and
// reactions. Neither read orders its rows, because the fold does not depend on their order
func storedGenerations(ctx context.Context, q querier, segments string) ([]sessions.Paged, error) {
	rows, err := placedRows(ctx, q, `SELECT `+placedColumns+` FROM messages WHERE session_id IN (SELECT value FROM json_each(?)) AND `+
		displayable("messages"), segments)
	if err != nil {
		return nil, err
	}
	unshown, err := unshownRows(ctx, q, segments)
	if err != nil {
		return nil, err
	}
	// The lineage rule: rows join across the segments by uid, a message takes the place of its lowest slot, which is the id of the first row
	// stored of it, and a message whose newest row of any kind was taken back shows nothing
	folded := shown(append(rows, unshown...), shownFold{Removed: true})
	messages := make([]*sessionsv1.Message, len(folded))
	out := make([]sessions.Paged, len(folded))
	for i, row := range folded {
		messages[i] = row.Message
		out[i] = sessions.Paged{Message: row.Message, Key: sessions.PageKey{Position: row.Slot, Durable: row.Slot}}
	}
	// A bare tool marker as the text of an assistant message with tool calls reads as no text, as in every replay read
	unmarked(messages)
	if err := reacted(ctx, q, messages); err != nil {
		return nil, err
	}
	return out, nil
}

// unshownRows reads the rows of the segments that no user is shown, model-only rows and rows a rewind took back, with only their slot, id,
// uid and state, so the fold of a lineage tells the messages whose newest row was taken back without reading the bodies of those rows
func unshownRows(ctx context.Context, q querier, segments string) ([]placedRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(display_slot, id), id, message_uid, active, compacted, model_only FROM messages
		WHERE session_id IN (SELECT value FROM json_each(?)) AND NOT (`+displayable("messages")+`)`, segments)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placedRow
	for rows.Next() {
		m := &sessionsv1.Message{}
		var slot int64
		var active, compacted, modelOnly int
		if err := rows.Scan(&slot, &m.Id, &m.Uid, &active, &compacted, &modelOnly); err != nil {
			return nil, err
		}
		m.Compacted, m.Removed, m.ModelOnly = compacted != 0, active == 0 && compacted == 0, modelOnly != 0
		out = append(out, placedRow{Message: m, Slot: slot})
	}
	return out, rows.Err()
}

func (s *store) SegmentPage(ctx context.Context, id string, latest bool, after *sessions.PageKey, count int, inclusive bool) (sessions.SegmentPage, error) {
	var page sessions.SegmentPage
	err := s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		var from *int64
		if after != nil {
			place, found, err := cursorPlace(ctx, tx, id, after.Durable)
			if err != nil {
				return err
			}
			if !found {
				place = after.Position
			}
			if inclusive {
				if latest {
					place++
				} else {
					place--
				}
			}
			from = &place
		}
		rows, err := segmentRows(ctx, tx, id, latest, from, count)
		if err != nil {
			return err
		}
		page.Full = len(rows) == count
		if len(rows) == 0 {
			return nil
		}
		firsts, err := pageDurables(ctx, tx, id, rows)
		if err != nil {
			return err
		}
		messages := make([]*sessionsv1.Message, len(rows))
		page.Messages = make([]sessions.Paged, len(rows))
		for i, row := range rows {
			key := sessions.PageKey{Position: row.Slot, Durable: row.Slot}
			if first, ok := firsts[row.Message.GetUid()]; ok {
				key.Durable = min(key.Durable, first)
			}
			messages[i], page.Messages[i] = row.Message, sessions.Paged{Message: row.Message, Key: key}
		}
		// The last slot read in reading order: the oldest of a page read from the newest end, else the newest
		edge := page.Messages[len(page.Messages)-1].Key
		if latest {
			edge = page.Messages[0].Key
		}
		page.Edge, page.Start = &edge, rows[0].Slot
		unmarked(messages)
		return reacted(ctx, tx, messages)
	})
	if err != nil {
		return sessions.SegmentPage{}, err
	}
	return page, nil
}

// cursorPlace returns the slot where a message of the segment shows now, the message of the row with the id durable: the slot of its
// newest shown row, an active row before a folded one, else the slot of the live summary that carries its uid, else the row's own slot
// while a user is shown the row. It reports false when the segment has no such row or a rewind took the message back
func cursorPlace(ctx context.Context, q querier, id string, durable int64) (int64, bool, error) {
	var place sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(
		(SELECT COALESCE(c.display_slot, c.id) FROM messages c WHERE r.message_uid <> '' AND c.session_id = r.session_id
			AND c.message_uid = r.message_uid AND `+displayable("c")+` ORDER BY c.active DESC, c.id DESC LIMIT 1),
		(SELECT COALESCE(c.display_slot, c.id) FROM messages c WHERE r.message_uid <> '' AND c.session_id = r.session_id
			AND c.message_uid = r.message_uid AND c.active = 1 AND c.summary = 1 ORDER BY c.id DESC LIMIT 1),
		CASE WHEN `+displayable("r")+` THEN COALESCE(r.display_slot, r.id) END)
		FROM messages r WHERE r.id = ? AND r.session_id = ?`, durable, id).Scan(&place)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return place.Int64, place.Valid, nil
}

// segmentRows reads at most count shown messages of the segment past the slot from, nil for no bound, in reading order: the slots below from
// newest first when latest, else the slots above from oldest first. Each message is the row the shown-row rule picks, and the rows come back
// in display order, oldest first. A count below 0 reads every slot past from, as SQLite reads a negative limit
func segmentRows(ctx context.Context, q querier, id string, latest bool, from *int64, count int) ([]placedRow, error) {
	text, args := `SELECT `+placedColumns+` FROM messages m WHERE m.session_id = ? AND `+shownRow("m"), []any{id}
	order := ""
	if latest {
		order = " DESC"
	}
	if from != nil {
		bound := " > ?"
		if latest {
			bound = " < ?"
		}
		text, args = text+` AND COALESCE(m.display_slot, m.id)`+bound, append(args, *from)
	}
	rows, err := placedRows(ctx, q, text+` ORDER BY COALESCE(m.display_slot, m.id)`+order+`, m.id`+order+` LIMIT ?`, append(args, count)...)
	if err != nil {
		return nil, err
	}
	if latest {
		slices.Reverse(rows)
	}
	return rows, nil
}

// pageDurables returns, by uid, the id of the first row the segment stored of each message of the page, a folded row and a row taken back
// included, so a key holds the row that no compaction or rotation moves
func pageDurables(ctx context.Context, q querier, id string, rows []placedRow) (map[string]int64, error) {
	uids := make([]string, len(rows))
	for i, row := range rows {
		uids[i] = row.Message.GetUid()
	}
	list, err := storedIDs(uids)
	if err != nil {
		return nil, err
	}
	found, err := q.QueryContext(ctx, `SELECT message_uid, MIN(id) FROM messages WHERE session_id = ? AND message_uid IN (SELECT value FROM json_each(?))
		GROUP BY message_uid`, id, list)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	firsts := map[string]int64{}
	for found.Next() {
		var uid string
		var first int64
		if err := found.Scan(&uid, &first); err != nil {
			return nil, err
		}
		firsts[uid] = first
	}
	return firsts, found.Err()
}

// handoffHead is a shown message that HandoffRows asks about: its row id, its uid, and whether the row is in the lineage and can hold a
// handoff itself
type handoffHead struct {
	id    int64
	uid   string
	holds bool
}

func (s *store) HandoffRows(ctx context.Context, shown []int64, segments []string) (map[int64][]*sessionsv1.Message, error) {
	found := map[int64][]*sessionsv1.Message{}
	if len(shown) == 0 {
		return found, nil
	}
	asked, err := storedIDs(shown)
	if err != nil {
		return nil, err
	}
	lineage, err := storedIDs(segments)
	if err != nil {
		return nil, err
	}
	err = s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		var err error
		found, err = handoffRows(ctx, tx, asked, lineage)
		return err
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// handoffRows reads through q what HandoffRows returns for the shown rows whose ids asked holds as a JSON list, over the segments whose ids
// lineage holds. It makes at most three reads of messages, whatever the number of rows asked about: the shown rows by id without their
// bodies, the earlier copies of their messages along the session and uid index, and the whole rows of only those shown rows that can hold
// a handoff themselves. One more read fills the reactions of every row it returns
func handoffRows(ctx context.Context, q querier, asked, lineage string) (map[int64][]*sessionsv1.Message, error) {
	found := map[int64][]*sessionsv1.Message{}
	heads, err := handoffHeads(ctx, q, asked, lineage)
	if err != nil {
		return nil, err
	}
	var uids []string
	var holders []int64
	var below int64
	for _, head := range heads {
		if head.uid != "" {
			uids = append(uids, head.uid)
		}
		if head.holds {
			holders = append(holders, head.id)
		}
		below = max(below, head.id)
	}
	slices.Sort(uids)
	uids = slices.Compact(uids)
	var copies, bodies []*sessionsv1.Message
	if len(uids) > 0 {
		named, err := storedIDs(uids)
		if err != nil {
			return nil, err
		}
		if copies, err = query(ctx, q, `SELECT `+messageColumns+` FROM messages g INDEXED BY idx_messages_session_uid
			WHERE g.session_id IN (SELECT value FROM json_each(?1)) AND g.message_uid IN (SELECT value FROM json_each(?2)) AND g.id < ?3
			AND `+handoffHolder("g", "?4"), lineage, named, below, sessions.SummaryPrefix); err != nil {
			return nil, err
		}
	}
	if len(holders) > 0 {
		named, err := storedIDs(holders)
		if err != nil {
			return nil, err
		}
		if bodies, err = query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE id IN (SELECT value FROM json_each(?))`, named); err != nil {
			return nil, err
		}
	}
	// Each stored row is read once and gets its reactions once, and a row that two shown messages hold goes to the second as a copy
	byID := map[int64]*sessionsv1.Message{}
	var each []*sessionsv1.Message
	for _, m := range slices.Concat(copies, bodies) {
		if byID[m.GetId()] == nil {
			byID[m.GetId()] = m
			each = append(each, m)
		}
	}
	if err := reacted(ctx, q, each); err != nil {
		return nil, err
	}
	slices.SortFunc(copies, func(a, b *sessionsv1.Message) int { return cmp.Compare(a.GetId(), b.GetId()) })
	byUID := map[string][]int64{}
	for _, m := range copies {
		byUID[m.GetUid()] = append(byUID[m.GetUid()], m.GetId())
	}
	given := map[int64]bool{}
	give := func(row int64) *sessionsv1.Message {
		if given[row] {
			return proto.Clone(byID[row]).(*sessionsv1.Message)
		}
		given[row] = true
		return byID[row]
	}
	for _, head := range heads {
		var held []*sessionsv1.Message
		if head.uid != "" {
			for _, row := range byUID[head.uid] {
				if row < head.id {
					held = append(held, give(row))
				}
			}
		}
		if head.holds && byID[head.id] != nil {
			held = append(held, give(head.id))
		}
		if len(held) > 0 {
			found[head.id] = held
		}
	}
	return found, nil
}

// handoffHeads reads the shown rows with the ids in asked, in id order, without their bodies. A row holds a handoff itself only when it is
// a row of the lineage that can hold one
func handoffHeads(ctx context.Context, q querier, asked, lineage string) ([]handoffHead, error) {
	rows, err := q.QueryContext(ctx, `SELECT g.id, g.message_uid, COALESCE(g.session_id IN (SELECT value FROM json_each(?1)) AND `+
		handoffHolder("g", "?3")+`, 0) FROM messages g WHERE g.id IN (SELECT value FROM json_each(?2)) ORDER BY g.id`, lineage, asked,
		sessions.SummaryPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []handoffHead
	for rows.Next() {
		var head handoffHead
		var holds int64
		if err := rows.Scan(&head.id, &head.uid, &holds); err != nil {
			return nil, err
		}
		head.holds = holds != 0
		out = append(out, head)
	}
	return out, rows.Err()
}

func (s *store) HandoffsBefore(ctx context.Context, id string, before int64, handoffs []sessions.Handoff) ([]*sessionsv1.Message, error) {
	var uids, texts []string
	for _, handoff := range handoffs {
		if handoff.UID != "" {
			uids = append(uids, handoff.UID)
		} else {
			texts = append(texts, handoff.Text)
		}
	}
	if len(uids) == 0 && len(texts) == 0 {
		return nil, nil
	}
	slices.Sort(uids)
	slices.Sort(texts)
	named, err := storedIDs(slices.Compact(uids))
	if err != nil {
		return nil, err
	}
	stored, err := storedIDs(slices.Compact(texts))
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	err = s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		// A row holds the handoff copy g when it is g itself or a later row of g's message, it sits at a slot below before, and it is the
		// row the shown-row rule picks for its message. A handoff without a uid matches only a stored copy without one, by its text
		var err error
		if out, err = query(ctx, tx, `SELECT `+messageColumns+` FROM messages g WHERE g.session_id = ?1 AND `+handoffHolder("g", "?2")+`
			AND (g.message_uid IN (SELECT value FROM json_each(?3)) OR (g.message_uid = '' AND g.content IN (SELECT value FROM json_each(?4))))
			AND EXISTS (SELECT 1 FROM messages w WHERE w.session_id = g.session_id
				AND (w.id = g.id OR (g.message_uid <> '' AND w.message_uid = g.message_uid AND w.id > g.id))
				AND COALESCE(w.display_slot, w.id) < ?5 AND `+shownRow("w")+`)
			ORDER BY g.id`, id, sessions.SummaryPrefix, named, stored, before); err != nil {
			return err
		}
		return reacted(ctx, tx, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) CallsBefore(ctx context.Context, segments []string, before int64, limit int) ([][]*sessionsv1.ToolCall, error) {
	if len(segments) == 0 {
		return nil, nil
	}
	if limit < 1 {
		limit = sessions.CallsLimit
	}
	lineage, err := storedIDs(segments)
	if err != nil {
		return nil, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT tool_calls, COALESCE(tool_call_uids, '') FROM messages WHERE session_id IN (SELECT value FROM json_each(?))
		AND role = 'assistant' AND tool_calls IS NOT NULL AND id < ? ORDER BY id DESC LIMIT ?`, lineage, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]*sessionsv1.ToolCall
	for rows.Next() {
		var calls, uids string
		if err := rows.Scan(&calls, &uids); err != nil {
			return nil, err
		}
		out = append(out, withCallUIDs(decodeCalls(calls), uids))
	}
	return out, rows.Err()
}

func (s *store) CursorState(ctx context.Context, id string, through int64, lineage []string) (sessions.CursorState, error) {
	if len(lineage) == 0 {
		lineage = []string{id}
	}
	segments, err := storedIDs(lineage)
	if err != nil {
		return sessions.CursorState{}, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return sessions.CursorState{}, err
	}
	defer done()
	// Only the session itself takes appends, so its active rows count up to the cursor's row and the other segments count whole. The
	// revision is the transcript revision that every row edit moves and the reaction tally that every reaction write moves, because a
	// transcript shows the reactions of its messages
	var state sessions.CursorState
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM messages WHERE session_id IN (SELECT value FROM json_each(?1)) AND active = 1 AND (session_id <> ?2 OR id <= ?3)),
		(SELECT COUNT(*) FROM messages WHERE session_id IN (SELECT value FROM json_each(?1)) AND active = 0),
		(SELECT COALESCE(SUM(transcript_revision), 0) FROM sessions WHERE id IN (SELECT value FROM json_each(?1))) + `+reactionTally, segments, id,
		through).
		Scan(&state.Live, &state.Inactive, &state.Revision); err != nil {
		return sessions.CursorState{}, err
	}
	return state, nil
}

func (s *store) TranscriptLineage(ctx context.Context, id string) ([]string, error) {
	source, found, err := s.storedSource(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found || source != sessions.SourceSubagent {
		return []string{id}, nil
	}
	return s.ResumeLineage(ctx, id)
}

// storedSource returns the source of the session, and false when the store does not have the session
func (s *store) storedSource(ctx context.Context, id string) (string, bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	var source string
	err = db.QueryRowContext(ctx, `SELECT source FROM sessions WHERE id = ?`, id).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return source, true, nil
}
