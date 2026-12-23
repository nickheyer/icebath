package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Compression-lineage graph queries capped at sessions.ChainLimit hops with cycle detection.
// Root and ResumeTarget share the underlying queries used inside receipt transactions (ancestryOf and resumeFrom in compressing.go).

// continuationParent selects a session's parent when the session is a compression continuation.
const continuationParent = `SELECT p.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id
	WHERE c.id = ? AND c.relation = 'continuation' AND p.end_reason = 'compression'`

func sessionStored(ctx context.Context, q querier, id string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *store) Chain(ctx context.Context, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return chainFrom(ctx, db, id)
}

func (s *store) Root(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	chain, err := ancestryOf(ctx, db, id)
	if err != nil {
		return "", err
	}
	return chain[0], nil
}

func (s *store) ResumeTarget(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return id, err
	}
	defer done()
	// Resolve the tip first so walk errors still return the resolved tip session ID.
	tip, err := tipOn(ctx, db, id)
	if err != nil {
		return id, err
	}
	target, err := resumeFrom(ctx, db, tip)
	if err != nil {
		return tip, err
	}
	return target, nil
}

func (s *store) ResumeLineage(ctx context.Context, id string) ([]string, error) {
	if id == "" {
		return []string{id}, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return resumeLineage(ctx, db, id)
}

// resumeLineage returns the compression-continuation chain ending at id, oldest first. Non-continuation or missing sessions return [id].
func resumeLineage(ctx context.Context, q querier, id string) ([]string, error) {
	if stored, err := sessionStored(ctx, q, id); err != nil || !stored {
		if err != nil {
			return nil, err
		}
		return []string{id}, nil
	}
	chain := []string{id}
	seen := map[string]bool{id: true}
	for range sessions.ChainLimit {
		var parent string
		err := q.QueryRowContext(ctx, continuationParent, chain[len(chain)-1]).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if seen[parent] {
			break
		}
		seen[parent] = true
		chain = append(chain, parent)
	}
	slices.Reverse(chain)
	return chain, nil
}

func (s *store) Delegates(ctx context.Context, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return delegatesOf(ctx, db, id)
}

// delegatesOf returns all subagent sessions (and their continuation chains and nested subagents) spawned along id's ancestor chain,
// stopping at any branch boundary or subagent session.
func delegatesOf(ctx context.Context, q querier, id string) ([]string, error) {
	ancestry, err := ancestryOf(ctx, q, id)
	if err != nil {
		return nil, err
	}
	listed, err := json.Marshal(ancestry)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, relation FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, string(listed))
	if err != nil {
		return nil, err
	}
	relations := map[string]string{}
	for rows.Next() {
		var session, relation string
		if err := rows.Scan(&session, &relation); err != nil {
			rows.Close()
			return nil, err
		}
		relations[session] = relation
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var walked []string
	for _, session := range slices.Backward(ancestry) {
		relation := relations[session]
		if relation == sessions.RelationSubagent {
			break
		}
		walked = append(walked, session)
		if relation == sessions.RelationBranch {
			break
		}
	}
	taken := map[string]bool{}
	for _, session := range walked {
		taken[session] = true
	}
	var found []string
	for frontier := walked; len(frontier) > 0; {
		children, err := subagentChildren(ctx, q, frontier)
		if err != nil {
			return nil, err
		}
		var next []string
		for _, child := range children {
			if taken[child] {
				continue
			}
			chain, err := chainFrom(ctx, q, child)
			if err != nil {
				return nil, err
			}
			for _, segment := range chain {
				if !taken[segment] {
					taken[segment] = true
					next = append(next, segment)
				}
			}
		}
		found = append(found, next...)
		frontier = next
	}
	return found, nil
}

// subagentChildren returns direct subagent child session IDs of parents ordered by started_at, id.
func subagentChildren(ctx context.Context, q querier, parents []string) ([]string, error) {
	listed, err := json.Marshal(parents)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE relation = ? AND parent_session_id IN (SELECT value FROM json_each(?))
		ORDER BY started_at, id`, sessions.RelationSubagent, string(listed))
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

func (s *store) AncestorPrefix(ctx context.Context, id string) ([]*sessionsv1.Message, error) {
	if id == "" {
		return nil, nil
	}
	var prefix []*sessionsv1.Message
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			prefix, err = ancestorPrefix(ctx, q, id)
			return err
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return prefix, nil
}

// ancestorPrefix returns the display prefix messages from earlier segments in id's resume lineage (excluding rows stored in id itself),
// with reactions attached, bare tool-call markers cleared, and row IDs zeroed.
func ancestorPrefix(ctx context.Context, q querier, id string) ([]*sessionsv1.Message, error) {
	lineage, err := resumeLineage(ctx, q, id)
	if err != nil || len(lineage) <= 1 {
		return nil, err
	}
	states, err := lineageStates(ctx, q, lineage, "")
	if err != nil {
		return nil, err
	}
	folded := shown(states, shownFold{Removed: true})
	ids := make([]int64, len(folded))
	for i, row := range folded {
		ids[i] = row.Message.GetId()
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id FROM messages WHERE id IN (SELECT value FROM json_each(?)) AND session_id <> ?`, string(listed), id)
	if err != nil {
		return nil, err
	}
	earlier, err := collectIDs(rows)
	if err != nil {
		return nil, err
	}
	before := make(map[int64]bool, len(earlier))
	for _, row := range earlier {
		before[row] = true
	}
	ids = slices.DeleteFunc(ids, func(row int64) bool { return !before[row] })
	prefix, err := previewByIDs(ctx, q, ids, nil)
	if err != nil {
		return nil, err
	}
	if err := reacted(ctx, q, prefix); err != nil {
		return nil, err
	}
	// Strip bare tool markers from assistant messages with tool calls to match standard replay output.
	unmarked(prefix)
	for _, m := range prefix {
		m.Id = 0
	}
	return prefix, nil
}
