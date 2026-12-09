package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The hand-off of a local conversation whose current session a chat lane took over. A move of a chat onto a session (a handoff to a chat
// app, a /resume in a chat) stamps the chat's identity on that session, and when the session is the current target of a local
// conversation's receipt, the receipt can never restore the conversation again: the row no longer carries the route the receipt expects.
// Both steps below run inside the write of the verb that finds such receipts: movedReceipts finds them, and handOff moves the rest of each
// conversation onto the lane and releases its receipt. ReleaseHandedOff (bindings.go) runs them over every receipt of the lanes it is
// given, and StampPeer (peers.go) over the receipts whose current target the stamp moved

const (
	// laneColumns lists the chat identity columns that the earlier segments of a handed off conversation take from the row a chat lane
	// took over
	laneColumns = `session_key, surface, user_id, chat_id, chat_type, thread_id, display_name, origin_json, transport_profile`
	// movedTarget holds for a receipt r whose target row s a chat lane took over: the row is keyed, and by another key than the route
	// the receipt expects
	movedTarget = `COALESCE(s.session_key, '') <> '' AND s.session_key IS NOT r.route`
)

// laneTaken copies the chat identity of the row a lane took over, the target it binds first, onto every other session of the JSON list
// it binds second. The chat app copied is the one that holds the target now, its surface, and else the one that made it
var laneTaken = `UPDATE sessions SET (` + laneColumns + `) = (SELECT t.session_key, ` + surfaceOf("t") + `, t.user_id, t.chat_id, t.chat_type,
	t.thread_id, t.display_name, t.origin_json, t.transport_profile FROM sessions t WHERE t.id = ?1)
	WHERE id IN (SELECT value FROM json_each(?2)) AND id <> ?1`

// movedEvery reads every receipt whose current target a chat lane took over: its creation id, the target row and the chat app that holds
// the row now
var movedEvery = `SELECT r.session_id, s.id, ` + surfaceOf("s") + ` FROM session_receipts r JOIN sessions s ON s.id = r.target_id
	WHERE ` + movedTarget

// movedOf reads the same of the receipts whose current target is one of the ids of the JSON list it binds. Each id drives one probe of
// idx_receipts_target, whatever the planner learned of the table, so the read never grows with the receipts kept
var movedOf = `SELECT r.session_id, s.id, ` + surfaceOf("s") + ` FROM json_each(?) wanted
	CROSS JOIN session_receipts r INDEXED BY idx_receipts_target ON r.target_id = wanted.value CROSS JOIN sessions s ON s.id = r.target_id
	WHERE ` + movedTarget

// movedReceipts returns the local receipts whose current target a chat lane took over, by the creation id of each conversation: the row
// the lane took and the chat app that holds it now. Only the current target counts: an earlier segment that a lane took leaves the
// conversation local, and releasing its receipt would strand the transcript the receipt still restores. Nil targets reads every receipt
// (movedEvery), other targets only the receipts whose current target is one of them (movedOf), and an empty list reads nothing
func movedReceipts(ctx context.Context, q querier, targets []string) (map[string]authority.HandedOff, error) {
	moved := map[string]authority.HandedOff{}
	query, args := movedEvery, []any(nil)
	if targets != nil {
		if len(targets) == 0 {
			return moved, nil
		}
		listed, err := json.Marshal(targets)
		if err != nil {
			return nil, err
		}
		query, args = movedOf, []any{string(listed)}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner string
		var handed authority.HandedOff
		if err := rows.Scan(&owner, &handed.Row, &handed.Source); err != nil {
			return nil, err
		}
		moved[owner] = handed
	}
	return moved, rows.Err()
}

// handOff hands each conversation in moved to the chat lane that took its current target over, inside the caller's write, and returns the
// receipts it released and the sorted ids of every session whose row it changed. The earlier segments of the conversation, its creation
// id and every session its receipt lists, take the lane's chat identity from the target, so they open in the chat as history the lane
// moved past, where no receipt restores them locally any more. The conversation's title follows to the head of the segment the lane
// continues (titleFollowsHead). Then the receipt goes, its segment list with it, and the adoption binding under its creation id. A
// receipt whose stored lineage is not a list of session ids stays as it is, and its own reads refuse it
func handOff(ctx context.Context, tx *sql.Tx, moved map[string]authority.HandedOff) (map[string]authority.HandedOff, []string, error) {
	handed := map[string]authority.HandedOff{}
	var touched []string
	for _, owner := range slices.Sorted(maps.Keys(moved)) {
		target := moved[owner]
		lineage, ok, err := handedLineage(ctx, tx, owner)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		segments := []string{owner}
		for _, segment := range lineage {
			if !slices.Contains(segments, segment) {
				segments = append(segments, segment)
			}
		}
		listed, err := json.Marshal(segments)
		if err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, laneTaken, target.Row, string(listed)); err != nil {
			return nil, nil, err
		}
		head, err := segmentRoot(ctx, tx, segments, target.Row)
		if err != nil {
			return nil, nil, err
		}
		if err := titleFollowsHead(ctx, tx, owner, head); err != nil {
			return nil, nil, err
		}
		handed[owner] = target
		touched = append(append(touched, segments...), target.Row)
	}
	for _, owner := range slices.Sorted(maps.Keys(handed)) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_receipts WHERE session_id = ?`, owner); err != nil {
			return nil, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, adoptedPrefix+owner); err != nil {
			return nil, nil, err
		}
	}
	slices.Sort(touched)
	return handed, slices.Compact(touched), nil
}

// handedLineage returns the segments the receipt under the creation id lists, and false when its stored lineage is not a JSON list of
// session ids. A receipt that stores no lineage, and a creation id that holds no receipt, list no segments beyond the creation id
func handedLineage(ctx context.Context, q querier, owner string) ([]string, bool, error) {
	var stored sql.NullString
	err := q.QueryRowContext(ctx, `SELECT lineage_json FROM session_receipts WHERE session_id = ?`, owner).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, true, nil
	case err != nil:
		return nil, false, err
	case !stored.Valid:
		return nil, true, nil
	}
	var value any
	if json.Unmarshal([]byte(stored.String), &value) != nil {
		return nil, false, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, false, nil
	}
	lineage := make([]string, 0, len(items))
	for _, item := range items {
		id, ok := item.(string)
		if !ok {
			return nil, false, nil
		}
		lineage = append(lineage, id)
	}
	return lineage, true, nil
}

// segmentRoot returns the first row of the /new segment that ends at the target: back from the target through the sessions a summary
// ended before it, stopping at a session that ended any other way or that the store does not have. A target outside the segments is its
// own root
func segmentRoot(ctx context.Context, q querier, segments []string, target string) (string, error) {
	at := slices.Index(segments, target)
	if at < 0 {
		return target, nil
	}
	for at > 0 {
		var reason sql.NullString
		err := q.QueryRowContext(ctx, `SELECT end_reason FROM sessions WHERE id = ?`, segments[at-1]).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if reason.String != sessions.EndCompression {
			break
		}
		at--
	}
	return segments[at], nil
}

// titleRank ranks a stored title source: a title a person set above one a model wrote above one derived from the text, and a source
// outside those three as a derived title. A title without a source ranks as a person's
func titleRank(source sql.NullString) int {
	switch {
	case !source.Valid || source.String == sessions.TitleUser:
		return 2
	case source.String == sessions.TitleLLM:
		return 1
	}
	return 0
}

// titleFollowsHead moves the conversation's title from its creation id to the head that a chat lane continues, over a title of lower
// rank there, with its source and whether the conversation is hidden. A title of equal or higher rank on the head stays, and a creation id
// without a title, a head that is the creation id and a row the store does not have move nothing. Both titles are cleared before the head
// takes the title, so the title is never held twice in the profile
func titleFollowsHead(ctx context.Context, tx *sql.Tx, owner, head string) error {
	if head == owner {
		return nil
	}
	var title, source sql.NullString
	var hidden int
	err := tx.QueryRowContext(ctx, `SELECT title, title_source, hidden FROM sessions WHERE id = ?`, owner).Scan(&title, &source, &hidden)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case !title.Valid || title.String == "":
		return nil
	}
	var kept, keptSource sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT title, title_source FROM sessions WHERE id = ?`, head).Scan(&kept, &keptSource)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case kept.Valid && kept.String != "" && titleRank(keptSource) >= titleRank(source):
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL WHERE id IN (?, ?)`, owner, head); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ?, hidden = ? WHERE id = ?`, title, source, hidden, head)
	return err
}
