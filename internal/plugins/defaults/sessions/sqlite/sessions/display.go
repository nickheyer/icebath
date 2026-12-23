package sessions

import (
	"cmp"
	"context"
	"slices"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Display visibility and slot rules: rows sharing message_uid represent the same logical message, positioned at its display slot
// (COALESCE(display_slot, id)). Among non-internal, non-rewound candidates for a uid, the highest active flag then highest id wins.
// shownRow implements this in SQL, and shown implements it in Go across multiple sessions.

// displayable returns the SQL predicate excluding internal-only and rewound rows, matching the display page index.
func displayable(alias string) string {
	return alias + `.model_only = 0 AND (` + alias + `.active = 1 OR ` + alias + `.compacted = 1)`
}

// shownRow returns the SQL predicate selecting the highest-priority visible row per message_uid in a session.
func shownRow(alias string) string {
	return displayable(alias) + ` AND NOT EXISTS (SELECT 1 FROM messages peer WHERE peer.session_id = ` + alias + `.session_id AND peer.message_uid = ` +
		alias + `.message_uid AND ` + displayable("peer") + ` AND (peer.active > ` + alias + `.active OR (peer.active = ` + alias + `.active AND peer.id > ` +
		alias + `.id)))`
}

// placedColumns prefixes messageColumns with the display slot column.
const placedColumns = `COALESCE(display_slot, id), ` + messageColumns

// placedRow pairs a message with its display slot (or its minimum message_uid slot after shown folding).
type placedRow struct {
	Message *sessionsv1.Message
	Slot    int64
}

// scanPlaced reads a row structured as placedColumns.
func scanPlaced(row scanner) (placedRow, error) {
	var slot int64
	m, err := scanMessage(slotFirst{row: row, slot: &slot})
	return placedRow{Message: m, Slot: slot}, err
}

// slotFirst scans the leading display slot before delegating message columns to scanMessage.
type slotFirst struct {
	row  scanner
	slot *int64
}

func (s slotFirst) Scan(dest ...any) error {
	return s.row.Scan(append([]any{s.slot}, dest...)...)
}

// placedRows runs query and returns all rows scanned with placedColumns.
func placedRows(ctx context.Context, q querier, text string, args ...any) ([]placedRow, error) {
	rows, err := q.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placedRow
	for rows.Next() {
		row, err := scanPlaced(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// shownFold configures how shown collapses rows into visible user messages.
type shownFold struct {
	// Removed indicates rewound rows are present so a uid with an inactive or rewound latest row stays hidden across earlier sessions.
	Removed bool
}

// shown folds rows across sessions by message_uid, choosing the highest active flag then highest id among visible candidates
// and ordering results by minimum display slot per uid.
func shown(rows []placedRow, f shownFold) []placedRow {
	type message struct {
		best   placedRow
		held   bool
		place  int64
		newest int64
		gone   bool
	}
	byUID := map[string]*message{}
	var uids []string
	for _, row := range rows {
		m := row.Message
		uid := m.GetUid()
		at, ok := byUID[uid]
		if !ok {
			at = &message{place: row.Slot}
			byUID[uid] = at
			uids = append(uids, uid)
		}
		at.place = min(at.place, row.Slot)
		if m.GetId() >= at.newest {
			at.newest, at.gone = m.GetId(), m.GetRemoved()
		}
		if m.GetModelOnly() || m.GetRemoved() {
			continue
		}
		if !at.held || outshows(m, at.best.Message) {
			at.best, at.held = row, true
		}
	}
	var out []placedRow
	for _, uid := range uids {
		at := byUID[uid]
		if !at.held || f.Removed && at.gone {
			continue
		}
		out = append(out, placedRow{Message: at.best.Message, Slot: at.place})
	}
	slices.SortStableFunc(out, func(a, b placedRow) int { return cmp.Compare(a.Slot, b.Slot) })
	return out
}

// outshows reports whether candidate a supersedes candidate b for the same message_uid.
func outshows(a, b *sessionsv1.Message) bool {
	if live := !a.GetCompacted() && !a.GetRemoved(); live != (!b.GetCompacted() && !b.GetRemoved()) {
		return live
	}
	return a.GetId() > b.GetId()
}
