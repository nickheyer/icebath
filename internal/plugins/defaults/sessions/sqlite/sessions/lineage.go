package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The walks of sessions.Lineage over the tree that parents form. A compression edge joins a continuation to a parent that ended for
// compression, and only Continue makes one. A branch, a subagent, a fork, a spawned session and the child a reset makes start a
// conversation of their own. Every walk follows at most sessions.ChainLimit steps and never comes back to a session it passed. Root and
// ResumeTarget run the bodies that the receipted reads of a worker run on their own transaction (ancestryOf and resumeFrom, compressing.go)

// continuationParent is the step a climb of a compression lineage takes from a session: its parent, when the session is the continuation
// of a parent that ended for compression
const continuationParent = `SELECT p.id FROM sessions c JOIN sessions p ON p.id = c.parent_session_id
	WHERE c.id = ? AND c.relation = 'continuation' AND p.end_reason = 'compression'`

// sessionStored reports whether the store has the session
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
	// The tip is found first, so a failure on the walk below it still hands back the tip as the session resolved so far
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

// resumeLineage returns the sessions a display resume of the session reads, oldest first and the session last: the climb from the session
// over each continuation of a parent that ended for compression. A branch, a subagent, a fork, a spawned session, the child a reset made,
// a session without a parent and a session the store does not have climb no step and read as the session alone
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

// delegatesOf lists the subagent sessions that belong to the session. The sessions walked are the session and its parents, from the
// session up its parent chain (ancestryOf), ending before a subagent session and after a branch. Below them it takes every subagent session
// one of them started, the compression chain of each, and then the subagent sessions those sessions started in turn, until a round finds
// none it did not take. A session walked is never listed, a subagent session walks nothing and lists nothing, and a session the store does
// not have has no subagent sessions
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

// subagentChildren lists the subagent sessions that one of the parents started, in start order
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

// ancestorPrefix reads the prefix of the session on one view of the database: its resume lineage, the state of every row of the lineage's
// sessions folded by the lineage rule (shown with Removed), and then, in display order, the whole bodies of the shown rows that a session
// before it stores, with their reactions and without their row ids, a bare tool marker read as no text (unmarked). A message whose shown
// row the session itself stores, a copy it carries forward included, belongs to the session and is not in the prefix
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
	// A bare tool marker as the text of an assistant message with tool calls reads as no text, as in every replay read
	unmarked(prefix)
	for _, m := range prefix {
		m.Id = 0
	}
	return prefix, nil
}
