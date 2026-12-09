package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A page of a transcript. A read of one session pages the shown messages by slot on the display page index, and the rows of the model
// view or of every row by id. A read over the compression lineage of a session joins the rows of its sessions by message uid, gives each
// message the place of its lowest slot, and cuts the page out of the folded messages in memory. Every route lists the page's rows first and
// then reads those rows once, whole or with long tool results cut. In this store the place of a shown message is the id of the first row
// stored with its uid, a row taken back included, and a page of the model view or of every row places each row at its own id, so the
// position and the durable id of every cursor a page gives out are one id

// shownEntry is one message of a read in reading order: First is the id of the first stored row of the message, Rep the id of the row the
// page returns for it, and Position the place the read orders it by
type shownEntry struct {
	First, Rep, Position int64
}

// pageShown cuts the page that a read asks for out of entries and reports whether messages remain past it, the way every in-memory page of
// shown messages is cut. With a cursor the page ends before the first entry whose first or returned row is the cursor's durable id, or
// failing that before the first entry placed at or after the cursor's position, and holds at most limit entries; more tells whether entries
// lie before it. A negative limit or offset counts from the end as a slice does, newest first when latest, and leaves more false. Latest
// takes the page offset entries from the newest end, and otherwise the page starts offset entries from the oldest end. A nil limit takes
// every entry that is left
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
			// The page would start past its own end, so it is empty, with messages before it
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

// sliced returns list[offset:][:limit] as a slice of a list does: a negative offset starts that many entries before the end, a negative
// limit drops that many entries from the end of what is left, a nil limit keeps all of it, and a bound past either end stops at the end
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
		// A session the store does not have reads as itself, which holds no rows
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

// pageIn reads the page over one view of the database: a lineage of more than one session by the lineage route, one session's shown
// messages by the display page index and its other views by id. It then reads the page's rows, cut by the previews of the read, with
// their reactions, and sets the cursor for the page before it when a latest read left older messages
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

// pageOf reads the rows that the entries return, cut by the previews of the read, fills their reactions and sets the cursor for the page
// before them when a latest read left older messages. root is the first session of the lineage the page was read from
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

// probeOf returns the LIMIT a read by SQL asks for and whether it can tell that more rows remain: one row past the limit when the limit
// and the offset are not negative, and otherwise the limit itself, with -1 for no limit, which SQLite reads as every row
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

// probed keeps the page out of the rows a read by SQL returned in reading order, one past the limit when it probed, and reports whether
// rows remain past the page: the newest rows when latest, else the oldest
func probed(raw []shownEntry, read sessions.Read, probing bool) ([]shownEntry, bool) {
	if !probing || len(raw) <= *read.Limit {
		return raw, false
	}
	if read.Latest {
		return raw[len(raw)-*read.Limit:], true
	}
	return raw[:*read.Limit], true
}

// indexedPage lists the shown messages of one session for a page, oldest first, on the display page index: the slots of the displayable
// rows, newest first when latest, each with its first candidate in the index, which is the row the shown-row rule picks. A cursor starts
// the page below the slot where its message shows now, the way a stored read finds it (cursorPlace), and below the cursor's position when
// the message was taken back or the row the cursor names is not in the session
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

// plainPage lists the rows of one session that the model view or the view of every row reads for a page, oldest first, by id: past
// read.After when it is set, else below the cursor's row, newest first when latest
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

// lineagePage lists the messages of a compression lineage for a page, oldest first. A latest page that has more messages before it is read
// from the newest sessions alone when no earlier session can change it (tailPage). Otherwise it reads the state of every row of the
// lineage's sessions that the view reads, without their bodies (lineageStates), folds them into one entry for each message uid and cuts the
// page out of the entries. The display view folds by the lineage rule, so a message shows its newest candidate at the place of its lowest
// slot and a message whose newest row of any kind was taken back shows nothing. The model view and the view of every row fold by
// foldGenerations: of the rows of a uid that are not model only, whatever their state, the active one and then the newest, at the lowest slot
// of any row of the uid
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
