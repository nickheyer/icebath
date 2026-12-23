package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Transcript pagination across display slots (via display page index) or row IDs (model and all-rows views).
// Compression lineage queries join segments by message_uid at each message's minimum slot and slice in memory.
// Queries fetch row references first and hydrate rows afterward with optional tool-output previews.

// shownEntry identifies a message in reading order: First stored row ID, representative row ID, and ordering Position.
type shownEntry struct {
	First, Rep, Position int64
}

// pageShown slices entries by cursor, offset, and limit (supporting negative bounds) and reports whether older entries remain.
func pageShown(entries []shownEntry, limit *int, offset int, latest bool, before *sessions.Cursor) ([]shownEntry, bool) {
	if before != nil {
		end := slices.IndexFunc(entries, func(e shownEntry) bool { return e.First == before.Durable || e.Rep == before.Durable })
		if end < 0 {
			end = slices.IndexFunc(entries, func(e shownEntry) bool { return e.Position >= before.Position })
		}
		if end < 0 {
			end = len(entries)
		}
		switch {
		case limit == nil:
			return entries[:end], false
		case *limit < 0:
			// Start exceeds total entries; return empty slice while preserving more.
			return entries[:0], true
		}
		start := max(0, end-*limit)
		return entries[start:end], start > 0
	}
	if limit != nil && *limit < 0 || offset < 0 {
		if !latest {
			return sliced(entries, offset, limit), false
		}
		newest := slices.Clone(entries)
		slices.Reverse(newest)
		page := sliced(newest, offset, limit)
		slices.Reverse(page)
		return page, false
	}
	if latest {
		end := max(0, len(entries)-offset)
		if limit == nil {
			return entries[:end], false
		}
		start := max(0, end-*limit)
		return entries[start:end], start > 0
	}
	start := min(offset, len(entries))
	if limit == nil {
		return entries[start:], false
	}
	end := start + min(*limit, len(entries)-start)
	return entries[start:end], *limit < len(entries)-offset
}

// sliced returns list[offset:][:limit] using Python-style negative bounds clamped to slice length.
func sliced(list []shownEntry, offset int, limit *int) []shownEntry {
	start := min(offset, len(list))
	if offset < 0 {
		start = max(0, len(list)+offset)
	}
	rest := list[start:]
	end := len(rest)
	if limit != nil {
		end = min(*limit, len(rest))
		if *limit < 0 {
			end = max(0, len(rest)+*limit)
		}
	}
	return rest[:end]
}

func (s *store) Page(ctx context.Context, id string, read sessions.Read) (sessions.Page, error) {
	if err := read.Check(); err != nil {
		return sessions.Page{}, err
	}
	segments := []string{id}
	if read.Lineage {
		lineage, err := s.ResumeLineage(ctx, id)
		if err != nil {
			return sessions.Page{}, err
		}
		// Unknown sessions return empty results cleanly.
		if len(lineage) > 0 {
			segments = lineage
		}
	}
	if read.Before != nil && !read.Before.Of(segments) {
		return sessions.Page{}, fault.Refuse(fault.ReasonInvalidParams, "before", "The page cursor belongs to another conversation.")
	}
	if read.Limit != nil && *read.Limit == 0 {
		return sessions.Page{}, nil
	}
	var page sessions.Page
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			page, err = pageIn(ctx, q, id, segments, read)
			return err
		})
		if err != nil {
			return sessions.Page{}, err
		}
		if held {
			break
		}
	}
	return page, nil
}

// pageIn selects entries across lineage, display index, or ID views, hydrates rows with previews and reactions,
// and attaches a cursor when latest reads have older entries remaining.
func pageIn(ctx context.Context, q querier, id string, segments []string, read sessions.Read) (sessions.Page, error) {
	var entries []shownEntry
	var more bool
	var err error
	switch {
	case len(segments) > 1:
		entries, more, err = lineagePage(ctx, q, segments, read)
	case read.View == sessions.Display:
		entries, more, err = indexedPage(ctx, q, id, read)
	default:
		entries, more, err = plainPage(ctx, q, id, read)
	}
	if err != nil {
		return sessions.Page{}, err
	}
	return pageOf(ctx, q, entries, more, segments[0], read)
}

// pageOf hydrates rows for entries with optional previews and reactions, returning a cursor for preceding entries when applicable.
func pageOf(ctx context.Context, q querier, entries []shownEntry, more bool, root string, read sessions.Read) (sessions.Page, error) {
	ids := make([]int64, len(entries))
	for i, e := range entries {
		ids[i] = e.Rep
	}
	messages, err := previewByIDs(ctx, q, ids, read.Previews)
	if err != nil {
		return sessions.Page{}, err
	}
	if err := reacted(ctx, q, messages); err != nil {
		return sessions.Page{}, err
	}
	page := sessions.Page{Messages: messages, More: more}
	if read.Latest && more && len(entries) > 0 {
		next := sessions.CursorFor(entries[0].Position, entries[0].First, read.View, root)
		page.Next = &next
	}
	return page, nil
}

// probeOf computes SQL LIMIT and whether one extra row is requested to detect more entries (-1 means unlimited).
func probeOf(read sessions.Read) (int64, bool) {
	if read.Limit == nil {
		return -1, false
	}
	limit := int64(*read.Limit)
	if limit < 0 || read.Offset < 0 {
		return limit, false
	}
	return min(limit, math.MaxInt64-1) + 1, true
}

// probed trims any probe row and returns entries in reading order along with the more flag.
func probed(raw []shownEntry, read sessions.Read, probing bool) ([]shownEntry, bool) {
	if !probing || len(raw) <= *read.Limit {
		return raw, false
	}
	if read.Latest {
		return raw[len(raw)-*read.Limit:], true
	}
	return raw[:*read.Limit], true
}

// indexedPage lists shown messages for one session via the display page index, picking the first candidate row per slot
// and falling back to cursor position when the cursor row was withdrawn or removed.
func indexedPage(ctx context.Context, q querier, id string, read sessions.Read) ([]shownEntry, bool, error) {
	probe, probing := probeOf(read)
	keyset, args := "", []any{id}
	if read.Before != nil {
		place, found, err := cursorPlace(ctx, q, id, read.Before.Durable)
		if err != nil {
			return nil, false, err
		}
		if !found {
			place = read.Before.Position
		}
		keyset, args = ` AND COALESCE(display_slot, id) < ?`, append(args, place)
	}
	direction := "ASC"
	if read.Latest {
		direction = "DESC"
	}
	rows, err := q.QueryContext(ctx, `WITH page AS (SELECT COALESCE(display_slot, id) AS slot FROM messages WHERE session_id = ? AND `+
		displayable("messages")+keyset+` GROUP BY COALESCE(display_slot, id) ORDER BY COALESCE(display_slot, id) `+direction+` LIMIT ? OFFSET ?)
		SELECT page.slot, (SELECT candidate.id FROM messages candidate WHERE candidate.session_id = ? AND COALESCE(candidate.display_slot, candidate.id) =
		page.slot AND `+displayable("candidate")+` ORDER BY candidate.active DESC, candidate.id DESC LIMIT 1) FROM page ORDER BY page.slot`,
		append(args, probe, read.Offset, id)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var raw []shownEntry
	for rows.Next() {
		var slot, row int64
		if err := rows.Scan(&slot, &row); err != nil {
			return nil, false, err
		}
		raw = append(raw, shownEntry{First: slot, Rep: row, Position: slot})
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	page, more := probed(raw, read, probing)
	return page, more, nil
}

// plainPage lists rows for model or all-rows views ordered by row ID, after read.After or before the cursor.
func plainPage(ctx context.Context, q querier, id string, read sessions.Read) ([]shownEntry, bool, error) {
	probe, probing := probeOf(read)
	bound, args := "", []any{id}
	switch {
	case read.After != 0:
		bound, args = ` AND id > ?`, append(args, read.After)
	case read.Before != nil:
		bound, args = ` AND id < ?`, append(args, read.Before.Durable)
	}
	text := `SELECT id FROM messages WHERE session_id = ?` + visible(read.View) + bound + ` ORDER BY id`
	if read.Latest {
		text += ` DESC`
	}
	if read.Limit != nil || read.Offset != 0 {
		text, args = text+` LIMIT ? OFFSET ?`, append(args, probe, read.Offset)
	}
	rows, err := q.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, false, err
	}
	ids, err := collectIDs(rows)
	if err != nil {
		return nil, false, err
	}
	if read.Latest {
		slices.Reverse(ids)
	}
	raw := make([]shownEntry, len(ids))
	for i, row := range ids {
		raw[i] = shownEntry{First: row, Rep: row, Position: row}
	}
	page, more := probed(raw, read, probing)
	return page, more, nil
}

// lineagePage lists messages across a compression lineage ordered oldest-first, using tailPage fast paths when earlier
// segments cannot change the window, and otherwise folding per-UID states (lineageStates) by view rules.
func lineagePage(ctx context.Context, q querier, segments []string, read sessions.Read) ([]shownEntry, bool, error) {
	filter, fold := "", foldGenerations
	if read.View == sessions.Model {
		filter = ` AND active = 1`
	}
	if read.View == sessions.Display {
		fold = func(rows []placedRow) []placedRow { return shown(rows, shownFold{Removed: true}) }
	}
	if page, ok, err := tailPage(ctx, q, segments, read, filter, fold); err != nil || ok {
		return page, ok, err
	}
	states, err := lineageStates(ctx, q, segments, filter)
	if err != nil {
		return nil, false, err
	}
	page, more := pageShown(shownEntries(fold(states)), read.Limit, read.Offset, read.Latest, read.Before)
	return page, more, nil
}

func (s *store) Expand(ctx context.Context, id string, message int64, lineage bool) (*sessionsv1.Message, error) {
	if id == "" || message <= 0 {
		return nil, nil
	}
	segments := []string{id}
	if lineage {
		var err error
		if segments, err = s.ResumeLineage(ctx, id); err != nil {
			return nil, err
		}
		if len(segments) == 0 {
			return nil, nil
		}
	}
	list, err := json.Marshal(segments)
	if err != nil {
		return nil, err
	}
	var found *sessionsv1.Message
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			found = nil
			m, err := scanMessage(q.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ? AND session_id IN (SELECT value FROM
				json_each(?)) AND `+displayable("messages"), message, string(list)))
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := reacted(ctx, q, []*sessionsv1.Message{m}); err != nil {
				return err
			}
			found = m
			return nil
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return found, nil
}
