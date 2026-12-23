package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Write guards and deletion-footprint queries executed inside store transactions.

// walkRounds bounds the fixed-point delete traversal over compression edges and delegated subagent subtrees.
const walkRounds = 1000

// liveWork returns active admission statuses (optionally including queued) and active worker execution statuses for session.
func liveWork(ctx context.Context, q querier, session string, queued bool) ([]string, error) {
	admitted := `'started', 'unknown'`
	if queued {
		admitted = `'queued', 'started', 'unknown'`
	}
	rows, err := q.QueryContext(ctx, `SELECT status FROM admissions WHERE session_id = ? AND status IN (`+admitted+`)
		UNION SELECT status FROM worker_executions WHERE session_id = ? AND status IN ('registered', 'running', 'unknown')`, session, session)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// refuseLiveWork rejects if any session in ids has unknown-outcome or active work, checking all sessions for deterministic verdicts.
func refuseLiveWork(ctx context.Context, q querier, queued bool, ids []string) error {
	busy := ""
	for _, id := range ids {
		statuses, err := liveWork(ctx, q, id, queued)
		if err != nil {
			return err
		}
		if slices.Contains(statuses, "unknown") {
			return fault.RefuseSession(fault.ReasonUnknownExecution, "session_id", "work on session "+id+" stopped without a known outcome", id)
		}
		if len(statuses) > 0 && busy == "" {
			busy = id
		}
	}
	if busy != "" {
		return fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "session "+busy+" has work running", busy)
	}
	return nil
}

// requireNotExecuting rejects if any session in ids has running or unknown-outcome work, allowing queued admissions.
func requireNotExecuting(ctx context.Context, q querier, ids ...string) error {
	return refuseLiveWork(ctx, q, false, ids)
}

// requireTargetAdvanceable guards target-advancing writes (reset, summary, model change), allowing queued admissions.
func (s *store) requireTargetAdvanceable(ctx context.Context, tx *sql.Tx, ids ...string) error {
	if err := requireNotExecuting(ctx, tx, ids...); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.requireUnleased(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// requireIdle guards mutating operations (delete, rewind, branch), rejecting queued, running, or unknown work and active locks or leases.
func (s *store) requireIdle(ctx context.Context, tx *sql.Tx, ids ...string) error {
	if err := refuseLiveWork(ctx, tx, true, ids); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.requireUnleased(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// requireUnleased rejects if session has a live compression lock, a live conversation turn lease, or another live process owner,
// deleting expired or dead-process locks and leases in the same transaction.
func (s *store) requireUnleased(ctx context.Context, tx *sql.Tx, id string) error {
	var ended sql.NullFloat64
	var reason, conversation string
	err := tx.QueryRowContext(ctx, `SELECT ended_at, COALESCE(end_reason, ''), COALESCE(NULLIF(conversation_id, ''), id) FROM sessions
		WHERE id = ?`, id).Scan(&ended, &reason, &conversation)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case ended.Valid && reason == sessions.EndCompression:
		return nil
	}
	live, err := s.liveHold(ctx, tx, "compression_locks", "session_id", id)
	if err != nil {
		return err
	}
	if live {
		return fault.CompressionInProgress(id)
	}
	if live, err = s.liveHold(ctx, tx, "session_turn_leases", "conversation_id", conversation); err != nil {
		return err
	}
	if live {
		return fault.TurnLeaseLost(id, "Session "+id+" has an active turn running. Try again after it finishes.")
	}
	return s.check(ctx, tx, id, false)
}

// liveHold reports whether the lock or lease for key is active, pruning expired or dead-process rows by matching holder.
func (s *store) liveHold(ctx context.Context, tx *sql.Tx, table, column, key string) (bool, error) {
	var holder string
	var expires float64
	err := tx.QueryRowContext(ctx, `SELECT holder, expires_at FROM `+table+` WHERE `+column+` = ?`, key).Scan(&holder, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	at := now()
	expired := leaseExpired(expires, at)
	if table == "compression_locks" {
		expired = lockExpired(expires, at)
	}
	if !expired && s.holderLives(holder) {
		return true, nil
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+column+` = ? AND holder = ?`, key, holder)
	return false, err
}

// holderLives reports whether holder's named process is running. Unstructured holders stay live until expiry.
func (s *store) holderLives(holder string) bool {
	key, named := authority.HolderProcess(holder)
	return !named || s.alive(key)
}

// continuationEdges returns sessions one compression step away from id in either direction.
func continuationEdges(ctx context.Context, q querier, id string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.id FROM sessions p JOIN sessions c ON c.parent_session_id = p.id
		WHERE p.id = ?1 AND p.end_reason = ?2 AND c.relation = ?3
		UNION SELECT p.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id WHERE c.id = ?1 AND p.end_reason = ?2 AND c.relation = ?3`,
		id, sessions.EndCompression, sessions.RelationContinuation)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// delegatedFrom returns all transitive subagent descendants of parents, excluding parents and stopping on cycles.
func delegatedFrom(ctx context.Context, q querier, parents []string) ([]string, error) {
	seen := map[string]bool{}
	for _, id := range parents {
		seen[id] = true
	}
	var found []string
	frontier := parents
	for len(frontier) > 0 {
		listed, err := json.Marshal(frontier)
		if err != nil {
			return nil, err
		}
		rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE relation = ? AND parent_session_id IN (SELECT value FROM json_each(?))
			ORDER BY id`, sessions.RelationSubagent, string(listed))
		if err != nil {
			return nil, err
		}
		children, err := collect(rows)
		if err != nil {
			return nil, err
		}
		frontier = nil
		for _, child := range children {
			if !seen[child] {
				seen[child] = true
				found = append(found, child)
				frontier = append(frontier, child)
			}
		}
	}
	return found, nil
}

// deleteTargets returns all sessions removed by deleting id (id first, followed by sorted local lineage, same-owner compression
// continuations, and delegated subagent subtrees). Returns storage_unavailable if a local receipt lineage fails validation.
func deleteTargets(ctx context.Context, q querier, id string, rule *authority.OwnerRule) ([]string, error) {
	owner, lineage, err := localLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	anchor := map[string]string{id: id, owner: id}
	for _, segment := range lineage {
		anchor[segment] = id
	}
	frontier := slices.Sorted(maps.Keys(anchor))
	for range walkRounds {
		found := map[string]string{}
		for _, at := range frontier {
			edges, err := continuationEdges(ctx, q, at)
			if err != nil {
				return nil, err
			}
			for _, next := range edges {
				if _, taken := anchor[next]; taken {
					continue
				}
				if _, taken := found[next]; taken {
					continue
				}
				same, err := sameHistoryOwner(ctx, q, anchor[at], next, rule)
				if err != nil {
					return nil, err
				}
				if same {
					found[next] = anchor[at]
				}
			}
		}
		delegated, err := delegatedFrom(ctx, q, frontier)
		if err != nil {
			return nil, err
		}
		for _, child := range delegated {
			if _, taken := anchor[child]; taken {
				continue
			}
			if _, taken := found[child]; !taken {
				found[child] = child
			}
		}
		if len(found) == 0 {
			break
		}
		maps.Copy(anchor, found)
		frontier = slices.Sorted(maps.Keys(found))
	}
	delete(anchor, id)
	return append([]string{id}, slices.Sorted(maps.Keys(anchor))...), nil
}

// receiptOwner returns the root local session ID if id's chat_id has a valid receipt listing id in its lineage, or id otherwise.
func receiptOwner(ctx context.Context, q querier, id string) (string, error) {
	var chat string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(chat_id, '') FROM sessions WHERE id = ?`, id).Scan(&chat)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if chat == "" || chat == id {
		return id, nil
	}
	var lineage sql.NullString
	err = q.QueryRowContext(ctx, `SELECT lineage_json FROM session_receipts WHERE session_id = ?`, chat).Scan(&lineage)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return id, nil
	case err != nil:
		return "", err
	}
	var segments []any
	if !lineage.Valid || json.Unmarshal([]byte(lineage.String), &segments) != nil {
		return id, nil
	}
	for _, segment := range segments {
		if text, ok := segment.(string); ok && text == id {
			return chat, nil
		}
	}
	return id, nil
}

// localLineage returns the local conversation's creation ID and validated lineage segments, or nil if no receipt exists.
func localLineage(ctx context.Context, q querier, id string) (string, []string, error) {
	owner, err := receiptOwner(ctx, q, id)
	if err != nil {
		return "", nil, err
	}
	receipt, found, err := storedReceipt(ctx, q, owner)
	if err != nil || !found {
		return owner, nil, err
	}
	if _, err := validTip(ctx, q, receipt); err != nil {
		return "", nil, err
	}
	return owner, receipt.Lineage, nil
}

// storedReceipt reads a creation receipt and its adoption marker, returning false if absent or storage_unavailable if lineage JSON is invalid.
func storedReceipt(ctx context.Context, q querier, id string) (authority.Binding, bool, error) {
	var principal, target string
	var lineage sql.NullString
	receipt := authority.Binding{Session: id}
	err := q.QueryRowContext(ctx, `SELECT profile, principal_id, request_id, route, target_id, lineage_json FROM session_receipts
		WHERE session_id = ?`, id).Scan(&receipt.Profile, &principal, &receipt.Request, &receipt.Route, &target, &lineage)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return authority.Binding{}, false, nil
	case err != nil:
		return authority.Binding{}, false, err
	}
	receipt.Principal = authority.Principal(principal)
	receipt.Entry = map[string]any{"session_id": target}
	receipt.Lineage = []string{id}
	if lineage.Valid {
		if err := json.Unmarshal([]byte(lineage.String), &receipt.Lineage); err != nil {
			return authority.Binding{}, false, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "stored receipt lineage is not a list of session IDs")
		}
	}
	_, adopted, err := meta(ctx, q, adoptedPrefix+id)
	if err != nil {
		return authority.Binding{}, false, err
	}
	if adopted {
		receipt.Adopted = id
	}
	return receipt, true, nil
}

// lineageTip validates a receipt's lineage against session rows and returns its tip session ID.
func lineageTip(ctx context.Context, q querier, receipt authority.Binding) (string, error) {
	broken := func(detail string) error {
		return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", detail)
	}
	if receipt.Adopted == "" && receipt.Session != authority.LocalID(receipt.Profile, receipt.Principal, receipt.Request) {
		return "", broken("receipt creation ID does not match profile, principal, and request ID")
	}
	lineage := receipt.Lineage
	if len(lineage) == 0 || len(slices.Compact(slices.Sorted(slices.Values(lineage)))) != len(lineage) {
		return "", broken("receipt lineage is empty or contains duplicate sessions")
	}
	if lineage[0] != receipt.Session || lineage[len(lineage)-1] != receipt.Target() {
		return "", broken("receipt lineage does not span from creation ID to target")
	}
	for i := 1; i < len(lineage); i++ {
		parent, child := lineage[i-1], lineage[i]
		var reason string
		err := q.QueryRowContext(ctx, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, parent).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) {
			return "", broken("session in receipt lineage is missing")
		}
		if err != nil {
			return "", err
		}
		var from, relation string
		err = q.QueryRowContext(ctx, `SELECT COALESCE(parent_session_id, ''), relation FROM sessions WHERE id = ?`, child).Scan(&from, &relation)
		if errors.Is(err, sql.ErrNoRows) {
			return "", broken("session in receipt lineage is missing")
		}
		if err != nil {
			return "", err
		}
		if from != parent {
			return "", broken("session in receipt lineage does not reference the preceding session as parent")
		}
		switch reason {
		case sessions.EndReset:
			if relation == sessions.RelationContinuation {
				return "", broken("session in receipt lineage continues a reset session as a compression continuation")
			}
		case sessions.EndCompression:
			step, err := compressionStep(ctx, q, parent)
			if err != nil {
				return "", err
			}
			if step != child {
				return "", broken("session in receipt lineage is not the active compression step")
			}
		default:
			return "", broken("session in receipt lineage did not end by reset or compression")
		}
	}
	tip := lineage[len(lineage)-1]
	step, err := compressionStep(ctx, q, tip)
	if err != nil {
		return "", err
	}
	if step != "" {
		return "", broken("receipt target already has a newer compression step")
	}
	return tip, nil
}

const (
	// stepTimes restricts timestamps used for compression-step ordering to [0, 4.2e9] seconds.
	stepTimes = `BETWEEN 0.0 AND 4200000000.0`
	// stepActive, stepNewest, and stepStarted extract trusted timestamps for continuation c, or NULL if outside stepTimes.
	stepActive  = `CASE WHEN c.last_activity_at ` + stepTimes + ` THEN c.last_activity_at END`
	stepNewest  = `(SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = c.id AND m.timestamp ` + stepTimes + `)`
	stepStarted = `CASE WHEN c.started_at ` + stepTimes + ` THEN c.started_at END`
	// stepRecency computes the freshest trusted activity or message timestamp for continuation c, falling back to started_at.
	stepRecency = `MAX(COALESCE(` + stepActive + `, ` + stepNewest + `, ` + stepStarted + `), COALESCE(` + stepNewest + `, ` + stepActive + `, ` +
		stepStarted + `))`
)

// compressionStep returns the next compression continuation after id, preferring compressed continuations, then open ones, ordered by recency.
func compressionStep(ctx context.Context, q querier, id string) (string, error) {
	var step string
	err := q.QueryRowContext(ctx, `SELECT c.id FROM sessions p JOIN sessions c ON c.parent_session_id = p.id
		WHERE p.id = ?1 AND p.end_reason = ?2 AND c.relation = ?3
		ORDER BY CASE WHEN c.end_reason = ?2 THEN 0 WHEN c.ended_at IS NULL THEN 1 ELSE 2 END, `+stepRecency+` DESC, c.started_at DESC, c.id DESC
		LIMIT 1`, id, sessions.EndCompression, sessions.RelationContinuation).Scan(&step)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return step, err
}

// DeleteFootprint returns all deletion targets for session under owner (session first, then sorted) and any direct child sessions.
func (s *store) DeleteFootprint(ctx context.Context, session string, owner *authority.OwnerRule) (authority.Footprint, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return authority.Footprint{}, err
	}
	defer done()
	targets, err := deleteTargets(ctx, db, session, owner)
	if err != nil {
		return authority.Footprint{}, typed(err, session)
	}
	listed, err := json.Marshal(targets)
	if err != nil {
		return authority.Footprint{}, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions WHERE parent_session_id IN (SELECT value FROM json_each(?))`, string(listed))
	if err != nil {
		return authority.Footprint{}, err
	}
	children, err := collect(rows)
	if err != nil {
		return authority.Footprint{}, err
	}
	return authority.Footprint{Targets: targets, Children: children}, nil
}
