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
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The guards below run inside the write transaction of a verb that publishes a new target for a session or rewrites a session: they
// refuse running work, work with an unknown outcome, a live turn lease and a live summary lock of another writer. The delete walk and
// the footprint read find what a delete of a session reaches. Every refusal is an error from package fault, and a verb of the runtime
// authority returns typed(err, session) for the session it acts on

// walkRounds is how many rounds the delete walk takes at most. A round adds the compression steps and the delegated sessions next to the
// sessions the round before added, and the walk stops early at the first round that adds none
const walkRounds = 1000

// liveWork returns the statuses of the live work on the session: admissions that started or whose outcome is unknown, queued ones too
// when queued is set, and worker executions that are registered, running or of unknown outcome. A worker has no queued state, so every
// worker that has not ended counts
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

// refuseLiveWork refuses while any of the sessions has live work: unknown_execution when any of them has work of unknown outcome, and
// session_busy otherwise. Every session is read before the verdict, so the refusal is the same whatever order the sessions come in
func refuseLiveWork(ctx context.Context, q querier, queued bool, ids []string) error {
	busy := ""
	for _, id := range ids {
		statuses, err := liveWork(ctx, q, id, queued)
		if err != nil {
			return err
		}
		if slices.Contains(statuses, "unknown") {
			return fault.Refuse(fault.ReasonUnknownExecution, "session_id", "work on session "+id+" stopped without a known outcome")
		}
		if len(statuses) > 0 && busy == "" {
			busy = id
		}
	}
	if busy != "" {
		return fault.Refuse(fault.ReasonSessionBusy, "session_id", "session "+busy+" has work running")
	}
	return nil
}

// requireNotExecuting refuses while a turn runs on any of the sessions or a worker of one of them has not ended, and while work on any of
// them has an unknown outcome. A queued input passes, because it waits for the conversation and runs on whatever session a change
// publishes as its target
func requireNotExecuting(ctx context.Context, q querier, ids ...string) error {
	return refuseLiveWork(ctx, q, false, ids)
}

// requireTargetAdvanceable is the guard of a write that publishes a new target for a conversation, such as a reset, a summary or a model
// change: no running work and no work of unknown outcome on any of the sessions, then no live turn lease and no live summary lock of
// another writer on each. A queued input passes, as in requireNotExecuting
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

// requireIdle is the guard of a write that rewrites or removes sessions, such as a delete, a rewind or a branch: no queued, started or
// unknown input and no live worker on any of the sessions, then no live turn lease and no live summary lock of another writer on each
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

// requireUnleased refuses a rewrite of the session while a summary lock or a turn lease on it is live. A lock or a lease that expired,
// or whose holder process has ended, is deleted in the same transaction, which also fences a late write of that holder. A session that
// compression ended is an ancestor whose live continuation carries the lease and the lock, so it is skipped. Last, the session must not
// be run by another live process. A missing session passes, and the caller decides what a missing session means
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
		return fault.TurnLeaseLost(id, "A turn is running in session "+id+", so nothing was changed. Try again once it finishes.")
	}
	return s.check(ctx, tx, id, false)
}

// liveHold reports whether the lock or lease row of the table under the key is live. A row that expired, or whose holder process has
// ended, is deleted with its holder named, so a row that another writer renewed in the meantime stays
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
	if expires > now() && s.holderLives(holder) {
		return true, nil
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+column+` = ? AND holder = ?`, key, holder)
	return false, err
}

// holderLives reports whether the process that a lock, lease or claim holder names still runs. A holder is the process key, or the key, a
// colon and what the process holds the row for. A holder with no key in it can't be checked, so it counts as live until it expires
func (s *store) holderLives(holder string) bool {
	key, named := authority.HolderProcess(holder)
	return !named || s.alive(key)
}

// continuationEdges returns the sessions one compression step away from the session, both ways: the continuations a summary made of it
// when compression ended it, and the session it continues when a summary ended that one. A branch, a subagent, a fork or a spawned
// session is not a continuation, whatever model settings it copied from its parent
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

// delegatedFrom returns every session that a subagent relation leads to from the parents, at every depth, never one of the parents. A
// chain of relations that comes back to a parent stops there, so a parent is never collected as its own descendant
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

// deleteTargets returns the sessions a delete of the session removes, the session first and the rest sorted. They are the session, the
// local conversation it belongs to with every segment the receipt of that conversation lists, every compression step of each of them
// both ways, and every session a subagent relation leads to from any of them, to a fixed point, so a summarized subagent's continuation
// goes with it. A compression step joins only when it belongs to the same history owner as the session the walk reached it from, so a
// parent link into another owner's chain stops the walk; a delegated subtree belongs to its parent and anchors its own chain. A local
// receipt whose lineage does not validate refuses storage_unavailable. The targets of a missing session are the session alone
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

// receiptOwner returns the creation id of the local conversation the session belongs to: the chat id of the session when the receipt
// under that id lists the session in its lineage, and the session itself otherwise, also for a missing session. A receipt under the chat
// id whose stored lineage is not a JSON list lists nothing, so a broken receipt of another conversation never stops a read, an end or a
// delete of the session, while the walk of that conversation's own receipt still refuses it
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

// localLineage returns the creation id of the local conversation the session belongs to, from receiptOwner, and the segments its receipt
// lists after the lineage validated. The segments are nil when the creation id holds no receipt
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

// storedReceipt returns the creation receipt of a local conversation as the walk reads it from session_receipts: its identity, the
// session its route targets now, and its lineage, where a receipt that stores none reads as the creation id alone. Adopted is set when an
// adoption binding is stored under the creation id. It returns false when the id holds no receipt, and refuses a stored lineage that is
// not a list of session ids as storage_unavailable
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
			return authority.Binding{}, false, fault.Refuse(fault.ReasonStorageUnavailable, "lineage", "the stored lineage of a receipt is not a list of session ids")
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

// lineageTip validates the lineage of a local receipt against the session rows and returns its tip, the session its route targets.
// The creation id must be LocalID of the receipt's profile, principal and request id unless the receipt is adopted, whose root
// lineageRoot (lineage_root.go) checks first in validTip. The lineage must not be empty, must have no repeats, must start at the
// creation id and end at the target, and each hop must be a reset continuation of a session that a reset ended or the next compression
// step of a session that a summary ended. The tip must have no further compression step. Anything else is storage_unavailable
func lineageTip(ctx context.Context, q querier, receipt authority.Binding) (string, error) {
	broken := func(detail string) error {
		return fault.Refuse(fault.ReasonStorageUnavailable, "lineage", detail)
	}
	if receipt.Adopted == "" && receipt.Session != authority.LocalID(receipt.Profile, receipt.Principal, receipt.Request) {
		return "", broken("the creation id of a receipt does not match its profile, sender and request id")
	}
	lineage := receipt.Lineage
	if len(lineage) == 0 || len(slices.Compact(slices.Sorted(slices.Values(lineage)))) != len(lineage) {
		return "", broken("the lineage of a receipt is empty or repeats a session")
	}
	if lineage[0] != receipt.Session || lineage[len(lineage)-1] != receipt.Target() {
		return "", broken("the lineage of a receipt does not run from its creation id to its target")
	}
	for i := 1; i < len(lineage); i++ {
		parent, child := lineage[i-1], lineage[i]
		var reason string
		err := q.QueryRowContext(ctx, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, parent).Scan(&reason)
		if errors.Is(err, sql.ErrNoRows) {
			return "", broken("a session in the lineage of a receipt is missing")
		}
		if err != nil {
			return "", err
		}
		var from, relation string
		err = q.QueryRowContext(ctx, `SELECT COALESCE(parent_session_id, ''), relation FROM sessions WHERE id = ?`, child).Scan(&from, &relation)
		if errors.Is(err, sql.ErrNoRows) {
			return "", broken("a session in the lineage of a receipt is missing")
		}
		if err != nil {
			return "", err
		}
		if from != parent {
			return "", broken("a session in the lineage of a receipt does not come from the session before it")
		}
		switch reason {
		case sessions.EndReset:
			if relation == sessions.RelationContinuation {
				return "", broken("a session in the lineage of a receipt continues a reset session as a summary")
			}
		case sessions.EndCompression:
			step, err := compressionStep(ctx, q, parent)
			if err != nil {
				return "", err
			}
			if step != child {
				return "", broken("a session in the lineage of a receipt is not the next step of its compression chain")
			}
		default:
			return "", broken("a session in the lineage of a receipt did not end by a reset or a summary")
		}
	}
	tip := lineage[len(lineage)-1]
	step, err := compressionStep(ctx, q, tip)
	if err != nil {
		return "", err
	}
	if step != "" {
		return "", broken("the target of a receipt has a newer compression step")
	}
	return tip, nil
}

const (
	// stepTimes holds for a stored time that the order of compression steps trusts: seconds from 0 to 4.2e9. A text, and a number past
	// the window such as one salvaged from a damaged page, is no time a session was active at
	stepTimes = `BETWEEN 0.0 AND 4200000000.0`
	// stepActive, stepNewest and stepStarted are the last activity, the newest message time and the start of the continuation c, each
	// NULL when it is no time stepTimes trusts
	stepActive  = `CASE WHEN c.last_activity_at ` + stepTimes + ` THEN c.last_activity_at END`
	stepNewest  = `(SELECT MAX(m.timestamp) FROM messages m WHERE m.session_id = c.id AND m.timestamp ` + stepTimes + `)`
	stepStarted = `CASE WHEN c.started_at ` + stepTimes + ` THEN c.started_at END`
	// stepRecency is how recent the continuation c is: the newer of its last activity and its newest message, its start when it has
	// neither, and NULL when it has no trusted time at all, which sorts it last
	stepRecency = `MAX(COALESCE(` + stepActive + `, ` + stepNewest + `, ` + stepStarted + `), COALESCE(` + stepNewest + `, ` + stepActive + `, ` +
		stepStarted + `))`
)

// compressionStep returns the next step of the compression chain after the session: the continuation a summary made of it when a summary
// ended it, and an empty text when it has none. Of several continuations, a continuation that compression ended comes first, then an
// open one, then the most recent by stepRecency, the latest started and the greatest id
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

// DeleteFootprint returns, in one read, what a delete of the session reaches under owner: the targets of the delete walk, the session
// first and the rest sorted, and every session whose parent is one of the targets. The targets of a missing session are the session
// alone, and a local receipt lineage on the walk that does not validate refuses storage_unavailable.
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
