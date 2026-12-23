package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Stored transcript queries for unattached client pagination: lineage visible messages with durable keys, keyset segment pages, embedded
// compaction handoffs, pre-page tool calls, and append/mutation counts for polling cursors. All message-returning queries populate
// reactions from the same consistent snapshot.

// storedIDs formats values as a JSON array for SQLite json_each queries, returning "[]" when empty.
func storedIDs[T any](values []T) (string, error) {
	if len(values) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(values)
	return string(data), err
}

// handoffHolder builds the SQL predicate for a message row (aliased by alias) that may contain a compaction handoff: a user or assistant
// summary row, or a row with content/api_content beginning with the summary prefix parameter bound to sessions.SummaryPrefix. Callers
// verify matched rows on decode.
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
	err = s.ledgerSnapshot(ctx, func(q querier) error {
		var err error
		out, err = storedGenerations(ctx, q, segments)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// storedGenerations reads visible messages across the JSON-listed segment IDs via q along with their durable keys and reactions.
// Neither query enforces output order because lineage folding is order-independent.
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
	// Lineage folding joins rows across segments by uid, positions each message at its lowest slot (its first stored row ID), and
	// hides any message with a rewound newest row.
	folded := shown(append(rows, unshown...), shownFold{Removed: true})
	messages := make([]*sessionsv1.Message, len(folded))
	out := make([]sessions.Paged, len(folded))
	for i, row := range folded {
		messages[i] = row.Message
		out[i] = sessions.Paged{Message: row.Message, Key: sessions.PageKey{Position: row.Slot, Durable: row.Slot}}
	}
	// A bare tool marker as text on an assistant message with tool calls renders as empty text, matching replay reads.
	unmarked(messages)
	if err := reacted(ctx, q, messages); err != nil {
		return nil, err
	}
	return out, nil
}

// unshownRows fetches non-display rows (model-only or rewound) with only slot, id, uid, and state so lineage folding can exclude
// rewound messages without reading full row bodies.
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
	err := s.ledgerSnapshot(ctx, func(q querier) error {
		page = sessions.SegmentPage{}
		var from *int64
		if after != nil {
			place, found, err := cursorPlace(ctx, q, id, after.Durable)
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
		rows, err := segmentRows(ctx, q, id, latest, from, count)
		if err != nil {
			return err
		}
		page.Full = len(rows) == count
		if len(rows) == 0 {
			return nil
		}
		firsts, err := pageDurables(ctx, q, id, rows)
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
		// Last slot read in traversal order: oldest on a newest-first page, otherwise newest.
		edge := page.Messages[len(page.Messages)-1].Key
		if latest {
			edge = page.Messages[0].Key
		}
		page.Edge, page.Start = &edge, rows[0].Slot
		unmarked(messages)
		return reacted(ctx, q, messages)
	})
	if err != nil {
		return sessions.SegmentPage{}, err
	}
	return page, nil
}

// cursorPlace returns the current display slot for the message identified by durable row ID in segment: its newest active
// or folded display row, or the active summary row with its uid, or the row's own slot if still visible. Returns false if missing or
// rewound.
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

// segmentRows reads up to count visible messages in segment relative to slot from (unbounded when nil): descending below from when
// latest is true, ascending above from otherwise. Each message resolves to its preferred visible row, returned oldest first. Negative
// count behaves as SQLite unlimited LIMIT.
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

// pageDurables returns, keyed by uid, the first stored row ID in segment for each message on the page (including folded and
// rewound rows) so durable keys remain stable across compaction and rotation.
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

// handoffHead records a queried shown message ID, its uid, and whether the row itself belongs to the lineage and may contain a handoff.
type handoffHead struct {
	id    int64
	uid   string
	holds bool
}

func (s *store) HandoffRows(ctx context.Context, shown []int64, segments []string) (map[int64][]*sessionsv1.Message, error) {
	found := map[int64][]*sessionsv1.Message{}
	if len(shown) == 0 && len(segments) == 0 {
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
	err = s.ledgerSnapshot(ctx, func(q querier) error {
		var err error
		found, err = handoffRows(ctx, q, asked, lineage)
		return err
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// handoffRows queries compaction handoff rows for the JSON-listed row IDs across the lineage segment IDs using at most three message
// queries: metadata-only head rows, historical copies plus standalone summaries (handoffCopies), and full row bodies for head rows that
// may themselves contain handoffs, followed by one reaction query for all returned rows.
func handoffRows(ctx context.Context, q querier, asked, lineage string) (map[int64][]*sessionsv1.Message, error) {
	found := map[int64][]*sessionsv1.Message{}
	var heads []handoffHead
	if asked != "[]" {
		var err error
		if heads, err = handoffHeads(ctx, q, asked, lineage); err != nil {
			return nil, err
		}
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
	named, err := storedIDs(slices.Compact(uids))
	if err != nil {
		return nil, err
	}
	copies, alone, trailing, standsBefore, err := handoffCopies(ctx, q, lineage, named, below)
	if err != nil {
		return nil, err
	}
	var bodies []*sessionsv1.Message
	if len(holders) > 0 {
		named, err := storedIDs(holders)
		if err != nil {
			return nil, err
		}
		if bodies, err = query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE id IN (SELECT value FROM json_each(?))`, named); err != nil {
			return nil, err
		}
	}
	// Deduplicate stored rows and reactions, attaching a row shared by two shown messages to the second as a copy.
	byID := map[int64]*sessionsv1.Message{}
	var each []*sessionsv1.Message
	for _, m := range slices.Concat(copies, alone, trailing, bodies) {
		if byID[m.GetId()] == nil {
			byID[m.GetId()] = m
			each = append(each, m)
		}
	}
	if err := reacted(ctx, q, each); err != nil {
		return nil, err
	}
	byRow := func(a, b *sessionsv1.Message) int { return cmp.Compare(a.GetId(), b.GetId()) }
	slices.SortFunc(copies, byRow)
	slices.SortFunc(alone, byRow)
	slices.SortFunc(trailing, byRow)
	byUID := map[string][]int64{}
	for _, m := range copies {
		byUID[m.GetUid()] = append(byUID[m.GetUid()], m.GetId())
	}
	aloneBefore := map[string][]int64{}
	for _, m := range alone {
		uid := standsBefore[m.GetId()]
		aloneBefore[uid] = append(aloneBefore[uid], m.GetId())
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
			// A standalone summary preceded the message and its embedded handoffs, so sort it first.
			for _, row := range aloneBefore[head.uid] {
				held = append(held, give(row))
			}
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
	for _, m := range trailing {
		found[0] = append(found[0], give(m.GetId()))
	}
	return found, nil
}

// handoffHeads reads metadata for the requested shown rows in ID order without bodies, marking rows eligible to contain a handoff.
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

// rollingOpening is the rolling-summary marker prefix: these rows are model-only and hidden from transcript handoff displays.
const rollingOpening = contexts.Handoff + "\n\n" + contexts.TaskHeading

// shownUID builds the SQL predicate testing whether a row's message (aliased by alias) has a user-visible row inside sessions matching
// within (a predicate on v.session_id).
func shownUID(alias, within string) string {
	return `EXISTS (SELECT 1 FROM messages v WHERE ` + within + ` AND v.message_uid = ` + alias + `.message_uid AND ` + displayable("v") + `)`
}

// loneHandoff builds the SQL predicate for a standalone compaction summary row (aliased by alias): an active or folded model-only row
// matching the handoff opening prefix, for a message with no user-visible row in sessions matching within, and not a rolling-summary
// marker. The transcript renders it as a compaction row right before the next visible message.
func loneHandoff(alias, within, opening, rolling string) string {
	return alias + `.model_only = 1 AND (` + alias + `.active = 1 OR ` + alias + `.compacted = 1) AND ` + handoffHolder(alias, opening) +
		` AND NOT (` + alias + `.role = 'assistant' AND instr(COALESCE(NULLIF(` + alias + `.api_content, ''), ` + alias + `.content, ''), ` +
		rolling + `) = 1) AND NOT ` + shownUID(alias, within)
}

// handoffCopies fetches in a single query across lineage segments all candidate handoff rows for uids named: historical copies with ID
// below below, and standalone summaries (loneHandoff) preceding any target message with that message's uid attached. Standalone summaries
// after every user-visible message in a segment belong to no message and appear last, found via one lookup back from the newest row.
func handoffCopies(ctx context.Context, q querier, lineage, named string, below int64) ([]*sessionsv1.Message, []*sessionsv1.Message,
	[]*sessionsv1.Message, map[int64]string, error) {
	within := `v.session_id IN (SELECT value FROM json_each(?1))`
	rows, err := q.QueryContext(ctx, `SELECT '', `+messageColumns+` FROM messages g INDEXED BY idx_messages_session_uid
		WHERE g.session_id IN (SELECT value FROM json_each(?1)) AND g.message_uid IN (SELECT value FROM json_each(?2)) AND g.id < ?3
		AND `+handoffHolder("g", "?4")+`
		UNION ALL
		SELECT lone.before_uid, `+messageColumns+` FROM (SELECT n.message_uid AS before_uid, s.id AS lone_id
			FROM messages n INDEXED BY idx_messages_session_uid JOIN messages s ON s.session_id = n.session_id AND s.id < n.id
			AND s.id > COALESCE((SELECT m.id FROM messages m WHERE m.session_id = n.session_id AND m.id < n.id AND `+shownUID("m", within)+`
				ORDER BY m.id DESC LIMIT 1), 0)
			WHERE n.session_id IN (SELECT value FROM json_each(?1)) AND n.message_uid IN (SELECT value FROM json_each(?2))
			AND `+loneHandoff("s", within, "?4", "?5")+`) lone JOIN messages ON messages.id = lone.lone_id
		UNION ALL
		SELECT NULL, `+messageColumns+` FROM (SELECT s.id AS stand_id FROM json_each(?1) seg JOIN messages s INDEXED BY idx_messages_session
			ON s.session_id = seg.value AND s.id > COALESCE((SELECT m.id FROM messages m INDEXED BY idx_messages_session
				WHERE m.session_id = seg.value AND `+shownUID("m", within)+` ORDER BY m.id DESC LIMIT 1), 0)
			WHERE `+loneHandoff("s", within, "?4", "?5")+`) stand JOIN messages ON messages.id = stand.stand_id`,
		lineage, named, below, sessions.SummaryPrefix, rollingOpening)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer rows.Close()
	var copies, alone, trailing []*sessionsv1.Message
	standsBefore := map[int64]string{}
	for rows.Next() {
		var before sql.NullString
		m, err := scanMessage(uidFirst{row: rows, uid: &before})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		switch {
		case !before.Valid:
			trailing = append(trailing, m)
		case before.String == "":
			copies = append(copies, m)
		default:
			alone, standsBefore[m.GetId()] = append(alone, m), before.String
		}
	}
	return copies, alone, trailing, standsBefore, rows.Err()
}

// uidFirst scans the leading uid column (NULL for trailing standalone summaries) before passing message columns to scanMessage.
type uidFirst struct {
	row scanner
	uid *sql.NullString
}

func (u uidFirst) Scan(dest ...any) error {
	return u.row.Scan(append([]any{u.uid}, dest...)...)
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
	err = s.ledgerSnapshot(ctx, func(q querier) error {
		out = nil
		// Assign handoff copy g to the shown message corresponding to g itself, a subsequent row of g's message, or (for standalone
		// summaries) the next visible message at a slot below before. Handoffs without a uid match only stored copies without one by text.
		within := `v.session_id = ?1`
		var err error
		if out, err = query(ctx, q, `SELECT `+messageColumns+` FROM messages g WHERE g.session_id = ?1 AND `+handoffHolder("g", "?2")+`
			AND (g.message_uid IN (SELECT value FROM json_each(?3)) OR (g.message_uid = '' AND g.content IN (SELECT value FROM json_each(?4))))
			AND EXISTS (SELECT 1 FROM messages w WHERE w.session_id = g.session_id
				AND (w.id = g.id OR (g.message_uid <> '' AND w.message_uid = g.message_uid AND w.id > g.id) OR (`+loneHandoff("g", within, "?2", "?6")+`
					AND w.message_uid = (SELECT n.message_uid FROM messages n WHERE n.session_id = g.session_id AND n.id > g.id
						AND `+shownUID("n", within)+` ORDER BY n.id LIMIT 1)))
				AND COALESCE(w.display_slot, w.id) < ?5 AND `+shownRow("w")+`)
			ORDER BY g.id`, id, sessions.SummaryPrefix, named, stored, before, rollingOpening); err != nil {
			return err
		}
		return reacted(ctx, q, out)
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
	// Only the active session receives appends, so count its active rows up to the cursor while counting earlier segments in full.
	// Revision combines transcript revision and reaction tally because transcripts display message reactions.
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

// storedSource returns the session source string, or false if the session does not exist in the store.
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
