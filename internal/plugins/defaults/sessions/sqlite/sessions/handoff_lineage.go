package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// Hand-off of local conversations when the target session was claimed by a chat lane (messaging surface or /resume).
// StampPeer (peers.go) and ReleaseHandedOff (bindings.go) use movedReceipts and handOff to migrate earlier segments onto the lane
// and release the local receipt.

const (
	// laneColumns lists the chat-identity columns copied from the claimed target row to earlier segments of a handed-off conversation.
	laneColumns = `session_key, surface, user_id, chat_id, chat_type, thread_id, display_name, origin_json, transport_profile`
	// movedTarget matches receipts where the target session has a non-empty session_key different from the receipt's route.
	movedTarget = `COALESCE(s.session_key, '') <> '' AND s.session_key IS NOT r.route`
)

// laneTaken returns the statement copying the target row's chat-identity columns onto the other segments listed in the bound JSON array.
var laneTaken = sync.OnceValue(func() string {
	return `UPDATE sessions SET (` + laneColumns + `) = (SELECT t.session_key, ` + surfaceOf("t") + `, t.user_id, t.chat_id, t.chat_type,
	t.thread_id, t.display_name, t.origin_json, t.transport_profile FROM sessions t WHERE t.id = ?1)
	WHERE id IN (SELECT value FROM json_each(?2)) AND id <> ?1`
})

// movedEvery returns the query for all receipts where the current target row has been claimed by a chat lane.
var movedEvery = sync.OnceValue(func() string {
	return `SELECT r.session_id, s.id, ` + surfaceOf("s") + ` FROM session_receipts r JOIN sessions s ON s.id = r.target_id
	WHERE ` + movedTarget
})

// movedOf returns the query for receipts where the current target is in the bound JSON ID list and has been claimed by a chat lane,
// probing idx_receipts_target.
var movedOf = sync.OnceValue(func() string {
	return `SELECT r.session_id, s.id, ` + surfaceOf("s") + ` FROM json_each(?) wanted
	CROSS JOIN session_receipts r INDEXED BY idx_receipts_target ON r.target_id = wanted.value CROSS JOIN sessions s ON s.id = r.target_id
	WHERE ` + movedTarget
})

// movedReceipts returns local receipts (keyed by creation ID) where the current target row was claimed by a chat lane.
// A nil targets slice scans all receipts; an empty slice returns an empty map without querying.
func movedReceipts(ctx context.Context, q querier, targets []string) (map[string]authority.HandedOff, error) {
	moved := map[string]authority.HandedOff{}
	query, args := movedEvery(), []any(nil)
	if targets != nil {
		if len(targets) == 0 {
			return moved, nil
		}
		listed, err := json.Marshal(targets)
		if err != nil {
			return nil, err
		}
		query, args = movedOf(), []any{string(listed)}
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

// handOff migrates each conversation in moved onto its claiming chat lane, moves the owner title to the segment root,
// and deletes the receipt, segment rows, and adoption marker, returning released receipts and sorted modified session IDs.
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
		if _, err := tx.ExecContext(ctx, laneTaken(), target.Row, string(listed)); err != nil {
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

// handedLineage returns the session IDs listed in owner's receipt lineage, or false if the stored JSON is not a string array.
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

// segmentRoot walks backward from target through compression-ended segments to find the root of the active /new segment.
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

// titleRank orders title sources by precedence: user (or unset) > LLM > derived (or unknown).
func titleRank(source sql.NullString) int {
	switch {
	case !source.Valid || source.String == sessions.TitleUser:
		return 2
	case source.String == sessions.TitleLLM:
		return 1
	}
	return 0
}

// titleFollowsHead moves owner's title, source, and hidden flag onto head if head does not have a title of equal or higher rank.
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
