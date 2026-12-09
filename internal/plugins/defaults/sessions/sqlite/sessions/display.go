package sessions

import (
	"cmp"
	"context"
	"slices"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The shown-row rule. Two rows of one session are the same message when their message_uid is equal: a copy, a twin and a moved row keep the
// uid of their source. The place of a row is its slot, COALESCE(display_slot, id), which insert writes once and which is the id of the first
// row the session stored with the uid. Of the rows of one uid, the candidates are those a user can be shown, and the row shown is the
// candidate with the greatest active flag and then the greatest id. A uid without a candidate shows nothing. shownRow is the SQL form of the
// rule and shown is its Go form, which also folds the rows of several sessions

// displayable returns the SQL condition for the rows under the alias that a user can be shown: rows that only the model reads and rows that
// a rewind took back are left out. It is the condition the display page index is made with
func displayable(alias string) string {
	return alias + `.model_only = 0 AND (` + alias + `.active = 1 OR ` + alias + `.compacted = 1)`
}

// shownRow returns the SQL condition that keeps, of the rows under the alias, the row that each message shows: a displayable row that no
// other displayable row with its uid in its session outshows, by the active flag and then the id
func shownRow(alias string) string {
	return displayable(alias) + ` AND NOT EXISTS (SELECT 1 FROM messages peer WHERE peer.session_id = ` + alias + `.session_id AND peer.message_uid = ` +
		alias + `.message_uid AND ` + displayable("peer") + ` AND (peer.active > ` + alias + `.active OR (peer.active = ` + alias + `.active AND peer.id > ` +
		alias + `.id)))`
}

// placedColumns are the columns that scanPlaced reads: the slot of the row and then messageColumns
const placedColumns = `COALESCE(display_slot, id), ` + messageColumns

// placedRow is a stored message with its place. A row read with placedColumns carries its own slot, and a row that shown returns carries
// the place of its message: the lowest slot among the rows of its uid
type placedRow struct {
	Message *sessionsv1.Message
	Slot    int64
}

// scanPlaced reads a row of placedColumns
func scanPlaced(row scanner) (placedRow, error) {
	var slot int64
	m, err := scanMessage(slotFirst{row: row, slot: &slot})
	return placedRow{Message: m, Slot: slot}, err
}

// slotFirst reads the slot of a row of placedColumns before handing the message columns to scanMessage
type slotFirst struct {
	row  scanner
	slot *int64
}

func (s slotFirst) Scan(dest ...any) error {
	return s.row.Scan(append([]any{s.slot}, dest...)...)
}

// placedRows runs a query that selects placedColumns and reads every row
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

// shownFold says how shown folds rows into the messages a user sees
type shownFold struct {
	// Removed says that the rows hold the rows a rewind took back as well, so a message whose newest row of any kind was taken back shows
	// nothing. A read over the sessions of a conversation sets it, so a rewind in a later session never brings back an earlier session's
	// copy of a message
	Removed bool
}

// shown folds rows into the messages a user sees, one for each uid, keyed on the uid alone. Of the rows of one uid, the candidates are the
// rows that are neither model only nor taken back, and the one shown is the candidate with the greatest active flag and then the greatest
// id. A uid without a candidate shows nothing. The messages come in the order of their place, the lowest slot among all rows of their uid,
// and each carries that place. Over the sessions of one conversation the rows are joined by uid the same way, since every session numbers
// its rows from one sequence of ids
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

// outshows reports whether the candidate a is shown in place of the candidate b of the same uid: an active row before a folded one, and
// then the newer row
func outshows(a, b *sessionsv1.Message) bool {
	if live := !a.GetCompacted() && !a.GetRemoved(); live != (!b.GetCompacted() && !b.GetRemoved()) {
		return live
	}
	return a.GetId() > b.GetId()
}
